//go:build windows

package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
	"unsafe"

	"github.com/tomer/waker/pkg/agentinstall"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

var (
	modPowrProf         = windows.NewLazySystemDLL("powrprof.dll")
	procSetSuspendState = modPowrProf.NewProc("SetSuspendState")
)

func enableShutdownPrivilege() error {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ADJUST_PRIVILEGES|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	var luid windows.LUID
	name, err := windows.UTF16PtrFromString("SeShutdownPrivilege")
	if err != nil {
		return err
	}
	if err := windows.LookupPrivilegeValue(nil, name, &luid); err != nil {
		return err
	}
	tp := windows.Tokenprivileges{
		PrivilegeCount: 1,
		Privileges: [1]windows.LUIDAndAttributes{{
			Luid:       luid,
			Attributes: windows.SE_PRIVILEGE_ENABLED,
		}},
	}
	return windows.AdjustTokenPrivileges(token, false, &tp, uint32(unsafe.Sizeof(tp)), nil, nil)
}

func suspendWindows() error {
	if err := enableShutdownPrivilege(); err != nil {
		return fmt.Errorf("enable SeShutdownPrivilege: %w", err)
	}
	r1, _, err := procSetSuspendState.Call(0, 1, 0)
	if r1 == 0 {
		return fmt.Errorf("SetSuspendState failed: %w", err)
	}
	return nil
}

type wakerService struct {
	bind  string
	port  int
	token string
}

func (s *wakerService) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}

	srv, errCh, err := startServer(s.bind, s.port, s.token)
	if err != nil {
		log.Printf("waker-agent failed to start: %v", err)
		changes <- svc.Status{State: svc.Stopped}
		return false, 1
	}

	changes <- svc.Status{State: svc.Running, Accepts: accepted}
	for {
		select {
		case err := <-errCh:
			if err != nil && err != http.ErrServerClosed {
				log.Printf("waker-agent server error: %v", err)
				changes <- svc.Status{State: svc.Stopped}
				return false, 1
			}
			changes <- svc.Status{State: svc.Stopped}
			return false, 0
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = srv.Shutdown(ctx)
				cancel()
				<-errCh
				changes <- svc.Status{State: svc.Stopped}
				return false, 0
			}
		}
	}
}

func runAsWindowsService(bind string, port int, token string) (bool, error) {
	isSvc, err := svc.IsWindowsService()
	if err != nil || !isSvc {
		return false, err
	}
	if p, err := agentinstall.DefaultPaths(); err == nil && p.Log != "" {
		if f, err := os.OpenFile(p.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
			defer f.Close()
			log.SetOutput(f)
		}
	}
	return true, svc.Run("WakerAgent", &wakerService{bind: bind, port: port, token: token})
}

func isWindowsElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

func elevateWindows(exe string, args []string) error {
	fmt.Fprintln(os.Stderr, "Requesting administrator privileges (UAC)...")
	argExpr := ""
	if len(args) > 0 {
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = agentinstall.PSQuote(a)
		}
		argExpr = " -ArgumentList @(" + strings.Join(quoted, ", ") + ")"
	}
	script := fmt.Sprintf("$ErrorActionPreference = 'Stop'; $p = Start-Process -FilePath %s%s -Verb RunAs -Wait -PassThru; exit $p.ExitCode", agentinstall.PSQuote(exe), argExpr)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
