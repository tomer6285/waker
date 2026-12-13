package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/atotto/clipboard"
	"github.com/spf13/cobra"
	"github.com/tomer/waker/pkg/agentinstall"
	"github.com/tomer/waker/pkg/config"
	"github.com/tomer/waker/pkg/distribution"
)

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
	if token == "" && host.OnSleep != nil {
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

func syncParsecAgentCheck(host *config.HostConfig, port int) {
	if host.OnConnect == nil || !strings.EqualFold(host.OnConnect.Type, "parsec") {
		return
	}
	for i := range host.Checks {
		if host.Checks[i].Type == "tcp" && host.Checks[i].Port == 22 {
			host.Checks[i].Port = port
		}
	}
}

func windowsInstallCommand(baseURL, release, explicitBind, fallbackBind string, port int, token string) (string, error) {
	prefix := strings.TrimRight(baseURL, "/") + "/latest/download/"
	if release != "latest" {
		if _, err := distribution.AssetName("waker-agent", "windows", "amd64"); err != nil {
			return "", err
		}
		prefix = strings.TrimRight(baseURL, "/") + "/download/" + release + "/"
	}
	bindExpr := fmt.Sprintf(`$bind = %s`, agentinstall.PSQuote(explicitBind))
	if explicitBind == "" {
		bindExpr = fmt.Sprintf(`$bind = ''
if (Get-Command tailscale -ErrorAction SilentlyContinue) { $bind = (tailscale ip -4 2>$null | Select-Object -First 1) }
elseif (Test-Path "$env:ProgramFiles\Tailscale\tailscale.exe") { $bind = (& "$env:ProgramFiles\Tailscale\tailscale.exe" ip -4 2>$null | Select-Object -First 1) }
if (-not $bind) { $bind = %s }`, agentinstall.PSQuote(fallbackBind))
	}
	script := fmt.Sprintf(`$ErrorActionPreference = 'Stop'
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
  $prov = Join-Path $dir 'provision.json'
  $json = (@{ bind = $bind.Trim(); port = %d; token = %s } | ConvertTo-Json)
  [System.IO.File]::WriteAllText($prov, $json, [System.Text.UTF8Encoding]::new($false))
  & $exe setup --provision-file $prov --no-pair
  if ($LASTEXITCODE -ne 0) { throw "waker-agent setup failed with exit code $LASTEXITCODE" }
  Remove-NetFirewallRule -DisplayName 'Waker Agent' -ErrorAction SilentlyContinue
  New-NetFirewallRule -DisplayName 'Waker Agent' -Direction Inbound -Protocol TCP -LocalPort %d -LocalAddress $bind.Trim() -Action Allow | Out-Null
} finally {
  Remove-Item -Recurse -Force $dir -ErrorAction SilentlyContinue
}`, agentinstall.PSQuote(prefix), bindExpr, port, agentinstall.PSQuote(token), port)
	runes := utf16.Encode([]rune(script))
	raw := make([]byte, len(runes)*2)
	for i, r := range runes {
		binary.LittleEndian.PutUint16(raw[i*2:], r)
	}
	return "powershell -NoProfile -ExecutionPolicy Bypass -EncodedCommand " + base64.StdEncoding.EncodeToString(raw), nil
}

func newSetupCommand() *cobra.Command {
	var pairing, binary, release, bind string
	var port int
	var windowsMode bool
	cmd := &cobra.Command{Use: "setup <host>", Short: "Install a sleep agent over SSH, or pair a Windows/local agent", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := loadCommandConfig(cmd)
		if err != nil {
			return err
		}
		host, err := cfg.FindHost(args[0])
		if err != nil {
			return fmt.Errorf("add the host first with waker add: %w", err)
		}
		if host.IP == "" {
			return fmt.Errorf("host needs an IP or hostname before setup")
		}
		var provision agentinstall.Config
		path, err := filepath.Abs(credentialPath(cfgFile, host.Name))
		if err != nil {
			return err
		}
		verifyTimeout := 20 * time.Second
		if pairing != "" {
			if windowsMode || cmd.Flags().Changed("bind") || cmd.Flags().Changed("port") || cmd.Flags().Changed("agent-binary") || cmd.Flags().Changed("release") {
				return fmt.Errorf("--pair-file cannot be combined with installation options")
			}
			provision, err = agentinstall.ReadConfig(pairing)
			if err != nil {
				return err
			}
		} else if windowsMode {
			if binary != "" {
				return fmt.Errorf("--windows cannot be combined with --agent-binary")
			}
			if !cmd.Flags().Changed("port") && host.OnSleep != nil && host.OnSleep.Port != 0 {
				port = host.OnSleep.Port
			}
			token, err := resolveSetupToken(path, host)
			if err != nil {
				return err
			}
			if err := agentinstall.WritePrivate(path, []byte(token+"\n")); err != nil {
				return err
			}
			psCmd, err := windowsInstallCommand(distribution.BaseURL, release, bind, host.IP, port, token)
			if err != nil {
				return err
			}
			provision = agentinstall.Config{Bind: host.IP, Port: port, Token: token}
			if err := clipboard.WriteAll(psCmd); err == nil {
				fmt.Fprintln(cmd.OutOrStdout(), "Copied Windows setup command to clipboard.")
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Paste this into PowerShell or Win+R on %s (e.g. via Parsec) and accept the UAC prompt:\n\n  %s\n\nWaiting up to 3 minutes for the agent to come online...\n", host.Name, psCmd)
			verifyTimeout = 3 * time.Minute
		} else {
			remote := agentinstall.Remote{Target: host.IP, In: cmd.InOrStdin(), Out: cmd.OutOrStdout(), Err: cmd.ErrOrStderr()}
			if host.SSH != nil {
				if host.SSH.User != "" {
					remote.Target = host.SSH.User + "@" + host.IP
				}
				if host.SSH.Port != 0 {
					remote.Args = append(remote.Args, "-p", fmt.Sprint(host.SSH.Port))
				}
				remote.Args = append(remote.Args, host.SSH.Args...)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "Detecting target platform over SSH...")
			platform, arch, err := remote.Probe(cmd.Context())
			if err != nil {
				if host.OnConnect != nil && strings.EqualFold(host.OnConnect.Type, "parsec") {
					return fmt.Errorf("%w\nHint: for Windows without OpenSSH, run: waker setup %s --windows", err, host.Name)
				}
				return err
			}
			if bind == "" {
				bind, err = remote.DetectBind(cmd.Context(), platform)
				if err != nil {
					return err
				}
			}
			if !cmd.Flags().Changed("port") && host.OnSleep != nil && host.OnSleep.Port != 0 {
				port = host.OnSleep.Port
			}
			token, err := resolveSetupToken(path, host)
			if err != nil {
				return err
			}
			provision = agentinstall.Config{Bind: bind, Port: port, Token: token}
			if err := provision.Validate(); err != nil {
				return err
			}
			temp, err := os.MkdirTemp("", "waker-setup-*")
			if err != nil {
				return err
			}
			defer os.RemoveAll(temp)
			if binary == "" {
				fmt.Fprintf(cmd.OutOrStdout(), "Downloading checksum-verified agent for %s/%s...\n", platform, arch)
				binary, err = distribution.Download(cmd.Context(), "waker-agent", platform, arch, release, temp)
				if err != nil {
					return err
				}
			}
			// Save before touching the target so a failed/interrupted install is recoverable.
			if err := agentinstall.WritePrivate(path, []byte(token+"\n")); err != nil {
				return err
			}
			if platform == "linux" {
				fmt.Fprintln(cmd.OutOrStdout(), "Installing on target; Linux may prompt for its sudo password...")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Installing on target...")
			}
			if err := remote.Install(cmd.Context(), binary, platform, provision); err != nil {
				return err
			}
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Verifying authenticated access from this client (no sleep request)...")
		ctx, cancel := context.WithTimeout(cmd.Context(), verifyTimeout)
		defer cancel()
		if err := agentinstall.Verify(ctx, host.IP, provision.Port, provision.Token); err != nil {
			return err
		}
		if err := agentinstall.WritePrivate(path, []byte(provision.Token+"\n")); err != nil {
			return err
		}
		host.OnSleep = &config.SleepAction{Type: "agent", Port: provision.Port, TokenFile: path}
		syncParsecAgentCheck(host, provision.Port)
		if err := cfg.Validate(); err != nil {
			return err
		}
		if err := cfg.Save(cfgFile); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s is ready. Sleep method saved; no token exports needed.\nUse waker sleep %s --wait when you want to test suspension.\n", host.Name, host.Name)
		return nil
	}}
	cmd.Flags().StringVar(&pairing, "pair-file", "", "Pair using the protected file exported by local agent setup")
	cmd.Flags().BoolVar(&windowsMode, "windows", false, "Generate and copy a one-line PowerShell setup command for Windows (no SSH required)")
	cmd.Flags().StringVar(&binary, "agent-binary", "", "Use an existing agent binary built for the target instead of downloading")
	cmd.Flags().StringVar(&release, "release", "latest", "Agent release version or latest")
	cmd.Flags().StringVar(&bind, "bind", "", "Target bind IP (default: detect target Tailscale address)")
	cmd.Flags().IntVar(&port, "port", 9876, "Agent port")
	return cmd
}
func init() {
	rootCmd.Version = distribution.Version
	rootCmd.AddCommand(newSetupCommand())
}
