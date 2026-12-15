package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/tomer/waker/pkg/agentinstall"
	"github.com/tomer/waker/pkg/config"
	"github.com/tomer/waker/pkg/distribution"
)

const setupCodeAlphabet = "abcdefghijkmnopqrstuvwxyz23456789"

type setupCallback struct {
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Bind     string `json:"bind"`
	Port     int    `json:"port"`
	MAC      string `json:"mac"`
}

func credentialPath(configPath, name string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(name)))
	return filepath.Join(filepath.Dir(configPath), "credentials", hex.EncodeToString(sum[:])+".token")
}

func resolveSetupToken(path string, host *config.HostConfig) (string, error) {
	secret, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	token := strings.TrimSpace(string(secret))
	if token == "" && host != nil && host.OnSleep != nil {
		if host.OnSleep.TokenFile != "" {
			b, err := os.ReadFile(host.OnSleep.TokenFile)
			if err != nil {
				return "", err
			}
			token = strings.TrimSpace(string(b))
		}
		if token == "" && host.OnSleep.TokenEnv != "" {
			token = os.Getenv(host.OnSleep.TokenEnv)
		}
		if token == "" {
			token = host.OnSleep.Token
		}
	}
	// Setup upgrades legacy short tokens to generated strong credentials.
	if len(token) < 32 {
		return agentinstall.NewToken()
	}
	return token, nil
}

func syncAgentChecks(host *config.HostConfig, port int, windowsMode bool) {
	isParsec := host.OnConnect != nil && strings.EqualFold(host.OnConnect.Type, "parsec")
	if !windowsMode && !isParsec {
		return
	}
	isSSH := host.OnConnect != nil && strings.EqualFold(host.OnConnect.Type, "ssh")
	var updated []config.CheckConfig
	hasPort := false
	for _, c := range host.Checks {
		if windowsMode && c.Type == "ping" {
			continue
		}
		if c.Type == "tcp" && c.Port == 22 && !isSSH {
			c.Port = port
		}
		if c.Type == "tcp" && c.Port == port {
			if hasPort {
				continue
			}
			hasPort = true
		}
		updated = append(updated, c)
	}
	if !hasPort {
		updated = append(updated, config.CheckConfig{Type: "tcp", Port: port})
	}
	host.Checks = updated
}

func newSetupCode(length int) (string, error) {
	buf := make([]byte, length)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, length)
	for i, b := range buf {
		out[i] = setupCodeAlphabet[int(b)%len(setupCodeAlphabet)]
	}
	return string(out), nil
}

func isTailscaleIP(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	_, cgnat, _ := net.ParseCIDR("100.64.0.0/10")
	return cgnat.Contains(ip4)
}

func detectControllerIP(useTailscale bool) (string, error) {
	if useTailscale {
		return agentinstall.DetectBind()
	}
	conn, err := net.DialTimeout("udp4", "1.1.1.1:80", time.Second)
	if err == nil {
		defer conn.Close()
		if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil && !addr.IP.IsLoopback() && !isTailscaleIP(addr.IP) {
			return addr.IP.String(), nil
		}
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				var ip net.IP
				switch v := a.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() && !isTailscaleIP(ip4) {
					return ip4.String(), nil
				}
			}
		}
	}
	return "", fmt.Errorf("could not detect a LAN IP address on this machine")
}

func releasePrefix(baseURL, release string) (string, error) {
	base := strings.TrimRight(baseURL, "/")
	if release == "" || release == "latest" {
		return base + "/latest/download/", nil
	}
	return base + "/download/" + release + "/", nil
}

func windowsBootstrapScript(prefix, explicitBind string, useTailscale bool, port int, token, callbackURL string) string {
	bindExpr := fmt.Sprintf(`$bind = %s`, agentinstall.PSQuote(explicitBind))
	if explicitBind == "" {
		if useTailscale {
			bindExpr = `$bind = ''
if (Get-Command tailscale -ErrorAction SilentlyContinue) { $bind = (tailscale ip -4 2>$null | Select-Object -First 1) }
elseif (Test-Path "$env:ProgramFiles\Tailscale\tailscale.exe") { $bind = (& "$env:ProgramFiles\Tailscale\tailscale.exe" ip -4 2>$null | Select-Object -First 1) }
if (-not $bind) {
  $bind = (Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue | Where-Object { $_.IPAddress -ne '127.0.0.1' -and $_.IPAddress -notlike '169.254.*' -and $_.PrefixOrigin -ne 'WellKnown' } | Select-Object -First 1 -ExpandProperty IPAddress)
}`
		} else {
			bindExpr = `$bind = (Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue | Where-Object { $_.IPAddress -ne '127.0.0.1' -and $_.IPAddress -notlike '169.254.*' -and $_.IPAddress -notmatch '^100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\.' -and $_.PrefixOrigin -ne 'WellKnown' } | Select-Object -First 1 -ExpandProperty IPAddress)`
		}
	}
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$asset = "waker-agent_windows_$arch.exe"
$prefix = %s
$dir = Join-Path $env:TEMP ("waker-" + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $dir -Force | Out-Null
try {
  $sumsPath = Join-Path $dir 'checksums.txt'
  Invoke-WebRequest -UseBasicParsing ($prefix + 'checksums.txt') -OutFile $sumsPath
  $expected = (Get-Content -Path $sumsPath | ForEach-Object { $f = ($_.Trim() -split '\s+'); if ($f.Count -eq 2 -and $f[1].TrimStart('*') -eq $asset) { $f[0] } } | Select-Object -First 1)
  if (-not $expected -or $expected.Length -ne 64) { throw "Release has no valid checksum for $asset" }
  $exe = Join-Path $dir $asset
  Invoke-WebRequest -UseBasicParsing ($prefix + $asset) -OutFile $exe
  $actual = (Get-FileHash -Path $exe -Algorithm SHA256).Hash.ToLowerInvariant()
  if ($actual -ne $expected.ToLowerInvariant()) { throw "Checksum mismatch for $asset" }
  %s
  $bind = "$bind".Trim()
  if (-not $bind) { throw "Could not detect target IP address" }
  $prov = Join-Path $dir 'provision.json'
  $json = (@{ bind = $bind; port = %d; token = %s } | ConvertTo-Json)
  [System.IO.File]::WriteAllText($prov, $json, [System.Text.UTF8Encoding]::new($false))
  & $exe setup --provision-file $prov --no-pair
  if ($LASTEXITCODE -ne 0) { throw "waker-agent setup failed with exit code $LASTEXITCODE" }
  Remove-NetFirewallRule -DisplayName 'Waker Agent' -ErrorAction SilentlyContinue
  New-NetFirewallRule -DisplayName 'Waker Agent' -Direction Inbound -Protocol TCP -LocalPort %d -LocalAddress $bind -Action Allow | Out-Null
  $mac = (Get-NetAdapter -ErrorAction SilentlyContinue | Where-Object { $_.Status -eq 'Up' -and $_.MacAddress -and $_.InterfaceDescription -notmatch 'Tailscale|Loopback|Virtual|Hyper-V|TAP|VPN' } | Select-Object -First 1 -ExpandProperty MacAddress)
  if (-not $mac) { $mac = (Get-NetAdapter -ErrorAction SilentlyContinue | Where-Object { $_.Status -eq 'Up' -and $_.MacAddress } | Select-Object -First 1 -ExpandProperty MacAddress) }
  $payload = (@{ hostname = $env:COMPUTERNAME; os = 'windows'; arch = $arch; bind = $bind; port = %d; mac = "$mac" } | ConvertTo-Json)
  Invoke-RestMethod -Method Post -Uri %s -ContentType 'application/json' -Body $payload | Out-Null
} finally {
  Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue
}
`, agentinstall.PSQuote(prefix), bindExpr, port, agentinstall.PSQuote(token), port, port, agentinstall.PSQuote(callbackURL))
}

func unixBootstrapScript(prefix, explicitBind string, useTailscale bool, port int, token, callbackURL string) string {
	bindExpr := fmt.Sprintf(`BIND=%s`, agentinstall.ShellQuote(explicitBind))
	if explicitBind == "" {
		if useTailscale {
			bindExpr = `BIND=""
if command -v tailscale >/dev/null 2>&1; then
  BIND=$(tailscale ip -4 2>/dev/null | head -n 1 || true)
elif [ -x /Applications/Tailscale.app/Contents/MacOS/Tailscale ]; then
  BIND=$(/Applications/Tailscale.app/Contents/MacOS/Tailscale ip -4 2>/dev/null | head -n 1 || true)
fi
if [ -z "$BIND" ]; then
  if [ "$OS" = "darwin" ]; then
    IFACE=$(route -n get default 2>/dev/null | awk '/interface:/{print $2; exit}')
    [ -n "$IFACE" ] && BIND=$(ipconfig getifaddr "$IFACE" 2>/dev/null || true)
  else
    BIND=$(ip route get 1.1.1.1 2>/dev/null | awk '{for (i=1;i<=NF;i++) if ($i=="src") {print $(i+1); exit}}')
  fi
fi`
		} else {
			bindExpr = `BIND=""
if [ "$OS" = "darwin" ]; then
  IFACE=$(route -n get default 2>/dev/null | awk '/interface:/{print $2; exit}')
  [ -n "$IFACE" ] && BIND=$(ipconfig getifaddr "$IFACE" 2>/dev/null || true)
else
  BIND=$(ip route get 1.1.1.1 2>/dev/null | awk '{for (i=1;i<=NF;i++) if ($i=="src") {print $(i+1); exit}}')
fi`
		}
	}
	return fmt.Sprintf(`#!/bin/sh
set -eu

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$OS" in
  linux|darwin) ;;
  *) echo "Unsupported OS: $OS" >&2; exit 1 ;;
esac

if [ "$OS" = "darwin" ] && [ "$(id -u)" -eq 0 ]; then
  echo "Run this command as the logged-in desktop user, without sudo." >&2
  exit 1
fi

ARCH=$(uname -m)
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

PREFIX=%s
ASSET="waker-agent_${OS}_${ARCH}"
DIR=$(mktemp -d)
trap 'rm -rf "$DIR"' EXIT

curl -fsSL "${PREFIX}checksums.txt" -o "$DIR/checksums.txt"
EXPECTED=$(awk -v a="$ASSET" '{f=$2; sub(/^\*/, "", f); if (f == a) {print $1; exit}}' "$DIR/checksums.txt")
if [ -z "$EXPECTED" ] || [ "${#EXPECTED}" -ne 64 ]; then
  echo "Release has no valid checksum for $ASSET" >&2
  exit 1
fi

EXE="$DIR/$ASSET"
curl -fsSL "${PREFIX}${ASSET}" -o "$EXE"
if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL=$(sha256sum "$EXE" | awk '{print $1}')
else
  ACTUAL=$(shasum -a 256 "$EXE" | awk '{print $1}')
fi
if [ "$ACTUAL" != "$EXPECTED" ]; then
  echo "Checksum mismatch for $ASSET" >&2
  exit 1
fi
chmod 0700 "$EXE"

%s
if [ -z "$BIND" ]; then
  echo "Could not detect target IP address." >&2
  exit 1
fi

PROV="$DIR/provision.json"
(umask 077; printf '{"bind":"%%s","port":%%d,"token":"%%s"}\n' "$BIND" %d %s > "$PROV")

if [ -r /dev/tty ]; then
  "$EXE" setup --provision-file "$PROV" --no-pair </dev/tty
else
  "$EXE" setup --provision-file "$PROV" --no-pair
fi

if [ "$OS" = "linux" ] && command -v ufw >/dev/null 2>&1; then
  if [ -r /dev/tty ]; then
    if sudo ufw status </dev/tty 2>/dev/null | grep -q "Status: active"; then
      sudo ufw allow to "$BIND" port %d proto tcp comment "Waker Agent" </dev/tty >/dev/null || true
    fi
  elif sudo -n ufw status 2>/dev/null | grep -q "Status: active"; then
    sudo -n ufw allow to "$BIND" port %d proto tcp comment "Waker Agent" >/dev/null || true
  fi
fi

HOST=$(hostname -s 2>/dev/null || hostname)
MAC=""
if [ "$OS" = "darwin" ]; then
  IFACE=$(route -n get default 2>/dev/null | awk '/interface:/{print $2; exit}')
  [ -n "$IFACE" ] && MAC=$(ifconfig "$IFACE" 2>/dev/null | awk '/ether/{print $2; exit}')
else
  IFACE=$(ip route show default 2>/dev/null | awk '/default/{print $5; exit}')
  [ -n "$IFACE" ] && [ -r "/sys/class/net/$IFACE/address" ] && MAC=$(cat "/sys/class/net/$IFACE/address")
fi

PAYLOAD=$(printf '{"hostname":"%%s","os":"%%s","arch":"%%s","bind":"%%s","port":%%d,"mac":"%%s"}' "$HOST" "$OS" "$ARCH" "$BIND" %d "$MAC")
curl -fsSL -X POST -H "Content-Type: application/json" -d "$PAYLOAD" %s >/dev/null
`, agentinstall.ShellQuote(prefix), bindExpr, port, agentinstall.ShellQuote(token), port, port, port, agentinstall.ShellQuote(callbackURL))
}

type setupServerOptions struct {
	ListenAddr    string
	AdvertiseHost string
	Prefix        string
	Bind          string
	UseTailscale  bool
	Port          int
	Token         string
}

func startSetupServer(opts setupServerOptions) (addr string, doneCh <-chan setupCallback, shutdown func(context.Context) error, err error) {
	code, err := newSetupCode(6)
	if err != nil {
		return "", nil, nil, err
	}
	ln, err := net.Listen("tcp", opts.ListenAddr)
	if err != nil {
		return "", nil, nil, err
	}
	tcpAddr := ln.Addr().(*net.TCPAddr)
	host := opts.AdvertiseHost
	if host == "" {
		host = tcpAddr.IP.String()
	}
	baseURL := fmt.Sprintf("http://%s/%s", net.JoinHostPort(host, fmt.Sprint(tcpAddr.Port)), code)
	cbCh := make(chan setupCallback, 1)

	mux := http.NewServeMux()
	mux.HandleFunc("/"+code+".ps1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(windowsBootstrapScript(opts.Prefix, opts.Bind, opts.UseTailscale, opts.Port, opts.Token, baseURL+"/done")))
	})
	mux.HandleFunc("/"+code+".sh", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(unixBootstrapScript(opts.Prefix, opts.Bind, opts.UseTailscale, opts.Port, opts.Token, baseURL+"/done")))
	})
	mux.HandleFunc("/"+code+"/done", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var cb setupCallback
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&cb); err != nil {
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}
		if ip := net.ParseIP(strings.TrimSpace(cb.Bind)); ip == nil || ip.IsUnspecified() || ip.IsMulticast() {
			http.Error(w, "invalid bind IP", http.StatusBadRequest)
			return
		}
		if cb.Port < 1 || cb.Port > 65535 {
			http.Error(w, "invalid port", http.StatusBadRequest)
			return
		}
		cb.Bind = strings.TrimSpace(cb.Bind)
		cb.Hostname = strings.TrimSpace(cb.Hostname)
		cb.MAC = strings.TrimSpace(cb.MAC)
		select {
		case cbCh <- cb:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return
		}
	}()
	return baseURL, cbCh, srv.Shutdown, nil
}

var detectSetupControllerIP = detectControllerIP

func newSetupCommand() *cobra.Command {
	var release, bind string
	var port int
	var timeout time.Duration
	var useTailscale bool
	cmd := &cobra.Command{
		Use:   "setup [host]",
		Short: "Install and pair a sleep agent via a temporary HTTP server",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadCommandConfig(cmd)
			if err != nil {
				return err
			}
			var requestedName string
			var existingHost *config.HostConfig
			if len(args) == 1 {
				requestedName = strings.TrimSpace(args[0])
				if h, err := cfg.FindHost(requestedName); err == nil {
					existingHost = h
				}
			}
			if !cmd.Flags().Changed("port") && existingHost != nil && existingHost.OnSleep != nil && existingHost.OnSleep.Port != 0 {
				port = existingHost.OnSleep.Port
			}
			prefix, err := releasePrefix(distribution.BaseURL, release)
			if err != nil {
				return err
			}
			tokenName := requestedName
			if existingHost != nil {
				tokenName = existingHost.Name
			}
			var existingCredPath string
			if tokenName != "" {
				existingCredPath, err = filepath.Abs(credentialPath(cfgFile, tokenName))
				if err != nil {
					return err
				}
			}
			token, err := resolveSetupToken(existingCredPath, existingHost)
			if err != nil {
				return err
			}
			controllerIP, err := detectSetupControllerIP(useTailscale)
			if err != nil {
				return err
			}
			listenAddr := ":0"
			if useTailscale {
				listenAddr = net.JoinHostPort(controllerIP, "0")
			}
			baseURL, cbCh, shutdown, err := startSetupServer(setupServerOptions{
				ListenAddr:    listenAddr,
				AdvertiseHost: controllerIP,
				Prefix:        prefix,
				Bind:          bind,
				UseTailscale:  useTailscale,
				Port:          port,
				Token:         token,
			})
			if err != nil {
				return err
			}
			defer func() {
				shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = shutdown(shutCtx)
			}()

			fmt.Fprintf(cmd.OutOrStdout(), "Run one of these commands on the target device:\n\n  Windows (PowerShell):\n    irm %s.ps1 | iex\n\n  macOS or Linux:\n    curl -fsSL %s.sh | sh\n\nWaiting up to %s for the target to complete setup...\n", baseURL, baseURL, timeout)

			waitCtx, waitCancel := context.WithTimeout(cmd.Context(), timeout)
			defer waitCancel()
			var cb setupCallback
			select {
			case cb = <-cbCh:
			case <-waitCtx.Done():
				return fmt.Errorf("timed out waiting for target device: %w", waitCtx.Err())
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Verifying authenticated access to %s:%d from this client (no sleep request)...\n", cb.Bind, cb.Port)
			verifyCtx, verifyCancel := context.WithTimeout(cmd.Context(), 20*time.Second)
			defer verifyCancel()
			if err := agentinstall.Verify(verifyCtx, cb.Bind, cb.Port, token); err != nil {
				return err
			}

			hostName := requestedName
			if hostName == "" {
				hostName = cb.Hostname
			}
			if hostName == "" {
				hostName = "host"
			}
			credPath, err := filepath.Abs(credentialPath(cfgFile, hostName))
			if err != nil {
				return err
			}
			if err := agentinstall.WritePrivate(credPath, []byte(token+"\n")); err != nil {
				return err
			}

			windowsMode := strings.EqualFold(cb.OS, "windows")
			if existingHost != nil {
				existingHost.IP = cb.Bind
				if existingHost.MAC == "" && cb.MAC != "" {
					existingHost.MAC = cb.MAC
				}
				existingHost.OnSleep = &config.SleepAction{Type: "agent", Port: cb.Port, TokenFile: credPath}
				syncAgentChecks(existingHost, cb.Port, windowsMode)
			} else {
				if cb.MAC == "" {
					return fmt.Errorf("target did not report a MAC address; add %s with waker add first", hostName)
				}
				newHost := config.HostConfig{
					Name:    hostName,
					MAC:     cb.MAC,
					IP:      cb.Bind,
					Checks:  []config.CheckConfig{{Type: "tcp", Port: cb.Port}},
					OnSleep: &config.SleepAction{Type: "agent", Port: cb.Port, TokenFile: credPath},
				}
				cfg.Hosts = append(cfg.Hosts, newHost)
			}
			if err := cfg.Validate(); err != nil {
				return err
			}
			if err := cfg.Save(cfgFile); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s is ready. Sleep method saved; no token exports needed.\nUse waker sleep %s --wait when you want to test suspension.\n", hostName, hostName)
			return nil
		},
	}
	cmd.Flags().StringVar(&release, "release", "latest", "Agent release version or latest")
	cmd.Flags().StringVar(&bind, "bind", "", "Target bind IP (default: detect target LAN address, or Tailscale with --tailscale)")
	cmd.Flags().BoolVar(&useTailscale, "tailscale", false, "Use Tailscale IP instead of LAN IP for setup and agent binding")
	cmd.Flags().IntVar(&port, "port", 9876, "Agent port")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "How long to wait for the target device")
	return cmd
}

func init() {
	rootCmd.Version = distribution.Version
	rootCmd.AddCommand(newSetupCommand())
}
