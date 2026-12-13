package agentinstall

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
)

type Remote struct {
	Target   string
	Args     []string
	Out, Err io.Writer
	In       io.Reader
}

func (r Remote) command(ctx context.Context, script string, tty bool) *exec.Cmd {
	args := append([]string(nil), r.Args...)
	args = append(args, "-o", "BatchMode=yes", "-o", "ConnectTimeout=10")
	if tty {
		args = append(args, "-t")
	}
	args = append(args, "--", r.Target, "/bin/sh -c "+ShellQuote(script))
	return exec.CommandContext(ctx, "ssh", args...)
}
func (r Remote) psCommand(ctx context.Context, script string, tty bool) *exec.Cmd {
	runes := utf16.Encode([]rune(script))
	raw := make([]byte, len(runes)*2)
	for i, ch := range runes {
		binary.LittleEndian.PutUint16(raw[i*2:], ch)
	}
	args := append([]string(nil), r.Args...)
	args = append(args, "-o", "BatchMode=yes", "-o", "ConnectTimeout=10")
	if tty {
		args = append(args, "-t")
	}
	args = append(args, "--", r.Target, "powershell", "-NoProfile", "-NonInteractive", "-EncodedCommand", base64.StdEncoding.EncodeToString(raw))
	return exec.CommandContext(ctx, "ssh", args...)
}
func (r Remote) output(ctx context.Context, script string) ([]byte, error) {
	cmd := r.command(ctx, script, false)
	cmd.Stderr = r.Err
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("SSH command failed: %w", err)
	}
	return b, nil
}
func (r Remote) psOutput(ctx context.Context, script string) ([]byte, error) {
	cmd := r.psCommand(ctx, script, false)
	cmd.Stderr = r.Err
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("SSH PowerShell command failed: %w", err)
	}
	return b, nil
}
func ParsePlatform(out string) (string, string, error) {
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return "", "", fmt.Errorf("could not detect remote OS/architecture")
	}
	platform, arch := strings.ToLower(fields[0]), strings.ToLower(fields[1])
	switch platform {
	case "linux", "darwin":
	case "windows", "windows_nt":
		platform = "windows"
	default:
		return "", "", fmt.Errorf("unsupported remote OS %q", fields[0])
	}
	switch arch {
	case "x86_64", "amd64":
		arch = "amd64"
	case "aarch64", "arm64":
		arch = "arm64"
	default:
		return "", "", fmt.Errorf("unsupported remote architecture %q", fields[1])
	}
	return platform, arch, nil
}
func (r Remote) Probe(ctx context.Context) (string, string, error) {
	if r.Target == "" || strings.HasPrefix(r.Target, "-") || strings.ContainsAny(r.Target, "\r\n\x00") {
		return "", "", fmt.Errorf("invalid SSH target")
	}
	if b, err := r.output(ctx, "uname -s && uname -m"); err == nil {
		return ParsePlatform(string(b))
	} else if b, psErr := r.psOutput(ctx, "Write-Output $env:OS; Write-Output $env:PROCESSOR_ARCHITECTURE"); psErr == nil {
		return ParsePlatform(string(b))
	} else {
		return "", "", err
	}
}
func (r Remote) DetectBind(ctx context.Context, platform string) (string, error) {
	var b []byte
	var err error
	if platform == "windows" {
		b, err = r.psOutput(ctx, `if (Get-Command tailscale -ErrorAction SilentlyContinue) { tailscale ip -4 } elseif (Test-Path "$env:ProgramFiles\Tailscale\tailscale.exe") { & "$env:ProgramFiles\Tailscale\tailscale.exe" ip -4 } else { exit 1 }`)
	} else {
		b, err = r.output(ctx, `if command -v tailscale >/dev/null 2>&1; then tailscale ip -4; elif [ -x /Applications/Tailscale.app/Contents/MacOS/Tailscale ]; then /Applications/Tailscale.app/Contents/MacOS/Tailscale ip -4; else exit 1; fi`)
	}
	if err != nil {
		return "", fmt.Errorf("could not detect target Tailscale address; use --bind with a specific target IP: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

var remoteDir = regexp.MustCompile(`^/tmp/waker-agent\.[A-Za-z0-9]+$`)

// Install stages files in a private remote directory. Credentials travel through
// SSH stdin, never command arguments. Only the service installation gets a TTY.
func (r Remote) Install(ctx context.Context, binary, platform string, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	executable, err := os.ReadFile(binary)
	if err != nil {
		return err
	}
	provision, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	binName := "waker-agent"
	if platform == "windows" {
		binName = "waker-agent.exe"
	}
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, f := range []struct {
		name string
		data []byte
		mode int64
	}{{binName, executable, 0700}, {"provision.json", provision, 0600}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data))}); err != nil {
			return err
		}
		if _, err := tw.Write(f.data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if platform == "windows" {
		return r.installWindows(ctx, &archive)
	}
	b, err := r.output(ctx, "umask 077; mktemp -d /tmp/waker-agent.XXXXXXXXXX")
	if err != nil {
		return err
	}
	dir := strings.TrimSpace(string(b))
	if !remoteDir.MatchString(dir) {
		return fmt.Errorf("remote returned an unexpected staging directory")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := r.output(cleanup, "rm -rf -- "+ShellQuote(dir)); err != nil {
			fmt.Fprintln(r.Err, "Could not remove remote staging directory:", dir)
		}
	}()
	upload := r.command(ctx, "umask 077; tar -xf - -C "+ShellQuote(dir), false)
	upload.Stdin, upload.Stdout, upload.Stderr = &archive, r.Out, r.Err
	if err := upload.Run(); err != nil {
		return fmt.Errorf("upload agent: %w", err)
	}
	command := ShellQuote(dir+"/waker-agent") + " setup --provision-file " + ShellQuote(dir+"/provision.json") + " --no-pair"
	if platform == "linux" {
		command = "if [ \"$(id -u)\" = 0 ]; then exec " + command + "; else exec sudo -- " + command + "; fi"
	}
	install := r.command(ctx, command, platform == "linux")
	install.Stdin, install.Stdout, install.Stderr = r.In, r.Out, r.Err
	if err := install.Run(); err != nil {
		return fmt.Errorf("remote setup failed (Linux needs sudo; macOS needs a logged-in desktop session): %w", err)
	}
	return nil
}

func (r Remote) installWindows(ctx context.Context, archive *bytes.Buffer) error {
	b, err := r.psOutput(ctx, "$d = Join-Path $env:TEMP ('waker-agent-' + [guid]::NewGuid().ToString('N')); New-Item -ItemType Directory -Path $d -Force | Out-Null; Write-Output $d")
	if err != nil {
		return err
	}
	dir := strings.TrimSpace(string(b))
	if dir == "" || strings.ContainsAny(dir, "\r\n\x00") {
		return fmt.Errorf("remote returned an unexpected staging directory")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := r.psOutput(cleanup, "Remove-Item -Recurse -Force -LiteralPath "+PSQuote(dir)); err != nil {
			fmt.Fprintln(r.Err, "Could not remove remote staging directory:", dir)
		}
	}()
	upload := r.psCommand(ctx, "tar.exe -xf - -C "+PSQuote(dir), false)
	upload.Stdin, upload.Stdout, upload.Stderr = archive, r.Out, r.Err
	if err := upload.Run(); err != nil {
		return fmt.Errorf("upload agent: %w", err)
	}
	cmd := fmt.Sprintf("& (Join-Path %s 'waker-agent.exe') setup --provision-file (Join-Path %s 'provision.json') --no-pair", PSQuote(dir), PSQuote(dir))
	install := r.psCommand(ctx, cmd, false)
	install.Stdin, install.Stdout, install.Stderr = r.In, r.Out, r.Err
	if err := install.Run(); err != nil {
		return fmt.Errorf("remote Windows setup failed (ensure the SSH user is an Administrator): %w", err)
	}
	return nil
}
