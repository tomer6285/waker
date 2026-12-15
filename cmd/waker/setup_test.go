package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tomer/waker/pkg/agentinstall"
	"github.com/tomer/waker/pkg/config"
)

func waitForSetupBaseURL(t *testing.T, buf interface{ String() string }) string {
	t.Helper()
	re := regexp.MustCompile(`http://127\.0\.0\.1:\d+/[a-z0-9]+`)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if m := re.FindString(buf.String()); m != "" {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for setup URL in output:\n%s", buf.String())
	return ""
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
	ch chan struct{}
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	n, err := s.b.Write(p)
	s.mu.Unlock()
	select {
	case s.ch <- struct{}{}:
	default:
	}
	return n, err
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestSetupServesScriptsAndPairsExistingHost(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts.yaml")
	oldCfg := cfgFile
	cfgFile = path
	defer func() { cfgFile = oldCfg }()

	oldDetect := detectSetupControllerIP
	detectSetupControllerIP = func(bool) (string, error) { return "127.0.0.1", nil }
	defer func() { detectSetupControllerIP = oldDetect }()

	credPath := credentialPath(path, "wintop")
	token := strings.Repeat("c", 64)
	if err := agentinstall.WritePrivate(credPath, []byte(token+"\n")); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/verify" || r.Method != http.MethodGet {
			t.Errorf("unexpected agent request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	agentPort, _ := strconv.Atoi(u.Port())

	cfg := &config.Config{
		Version: 1,
		Hosts: []config.HostConfig{{
			Name:      "wintop",
			IP:        u.Hostname(),
			MAC:       "BC:A8:A6:A6:F3:65",
			Checks:    []config.CheckConfig{{Type: "ping"}, {Type: "tcp", Port: 22}},
			OnConnect: &config.ConnectAction{Type: "parsec", PeerID: "peer123"},
		}},
	}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	out := &syncBuffer{ch: make(chan struct{}, 16)}
	cmd := newSetupCommand()
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"wintop", "--port", strconv.Itoa(agentPort), "--timeout", "10s"})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.Execute()
	}()

	baseURL := waitForSetupBaseURL(t, out)

	psResp, err := http.Get(baseURL + ".ps1")
	if err != nil {
		t.Fatalf("GET .ps1 failed: %v", err)
	}
	psBody, _ := io.ReadAll(psResp.Body)
	psResp.Body.Close()
	if psResp.StatusCode != http.StatusOK || !strings.Contains(string(psBody), "Get-Content -Path $sumsPath") {
		t.Fatalf("unexpected .ps1 response (%d):\n%s", psResp.StatusCode, string(psBody))
	}

	shResp, err := http.Get(baseURL + ".sh")
	if err != nil {
		t.Fatalf("GET .sh failed: %v", err)
	}
	shBody, _ := io.ReadAll(shResp.Body)
	shResp.Body.Close()
	if shResp.StatusCode != http.StatusOK || !strings.Contains(string(shBody), "waker-agent_${OS}_${ARCH}") {
		t.Fatalf("unexpected .sh response (%d):\n%s", shResp.StatusCode, string(shBody))
	}

	payload, _ := json.Marshal(setupCallback{
		Hostname: "WINTOP-PC",
		OS:       "windows",
		Arch:     "amd64",
		Bind:     u.Hostname(),
		Port:     agentPort,
		MAC:      "BC:A8:A6:A6:F3:65",
	})
	doneResp, err := http.Post(baseURL+"/done", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /done failed: %v", err)
	}
	doneResp.Body.Close()
	if doneResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /done returned %d", doneResp.StatusCode)
	}

	if err := <-errCh; err != nil {
		t.Fatalf("setup failed: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), fmt.Sprintf("irm %s.ps1 | iex", baseURL)) {
		t.Fatalf("missing irm command in output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), fmt.Sprintf("curl -fsSL %s.sh | sh", baseURL)) {
		t.Fatalf("missing curl command in output:\n%s", out.String())
	}
	if strings.Contains(out.String(), token) {
		t.Fatal("raw token leaked in output")
	}

	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	host, _ := saved.FindHost("wintop")
	if host.OnSleep == nil || host.OnSleep.Type != "agent" || host.OnSleep.Port != agentPort {
		t.Fatalf("unexpected on_sleep: %+v", host.OnSleep)
	}
	if len(host.Checks) != 1 || host.Checks[0].Type != "tcp" || host.Checks[0].Port != agentPort {
		t.Fatalf("expected windows checks updated to [tcp:%d], got %+v", agentPort, host.Checks)
	}
}

func TestSetupCreatesNewHostWithoutPriorAdd(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts.yaml")
	oldCfg := cfgFile
	cfgFile = path
	defer func() { cfgFile = oldCfg }()

	oldDetect := detectSetupControllerIP
	detectSetupControllerIP = func(bool) (string, error) { return "127.0.0.1", nil }
	defer func() { detectSetupControllerIP = oldDetect }()

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/verify" || r.Method != http.MethodGet {
			t.Errorf("unexpected agent request: %s %s", r.Method, r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	agentPort, _ := strconv.Atoi(u.Port())

	out := &syncBuffer{ch: make(chan struct{}, 16)}
	cmd := newSetupCommand()
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"--timeout", "10s"})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.Execute()
	}()

	baseURL := waitForSetupBaseURL(t, out)
	payload, _ := json.Marshal(setupCallback{
		Hostname: "macbook",
		OS:       "darwin",
		Arch:     "arm64",
		Bind:     u.Hostname(),
		Port:     agentPort,
		MAC:      "aa:bb:cc:dd:ee:ff",
	})
	doneResp, err := http.Post(baseURL+"/done", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /done failed: %v", err)
	}
	doneResp.Body.Close()

	if err := <-errCh; err != nil {
		t.Fatalf("setup failed: %v\n%s", err, out.String())
	}

	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	host, err := saved.FindHost("macbook")
	if err != nil {
		t.Fatalf("new host not saved: %v", err)
	}
	if host.IP != u.Hostname() || host.MAC != "aa:bb:cc:dd:ee:ff" {
		t.Fatalf("unexpected host identity: %+v", host)
	}
	if host.OnSleep == nil || host.OnSleep.Type != "agent" || host.OnSleep.Port != agentPort || host.OnSleep.TokenFile == "" {
		t.Fatalf("unexpected on_sleep: %+v", host.OnSleep)
	}
	if _, err := os.ReadFile(host.OnSleep.TokenFile); err != nil {
		t.Fatalf("missing credential file: %v", err)
	}
}

func TestSetupDoesNotPersistWhenVerificationFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts.yaml")
	oldCfg := cfgFile
	cfgFile = path
	defer func() { cfgFile = oldCfg }()

	oldDetect := detectSetupControllerIP
	detectSetupControllerIP = func(bool) (string, error) { return "127.0.0.1", nil }
	defer func() { detectSetupControllerIP = oldDetect }()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	agentPort, _ := strconv.Atoi(u.Port())

	cfg := &config.Config{Version: 1, Hosts: []config.HostConfig{{Name: "desktop", IP: u.Hostname(), MAC: "AA:BB:CC:DD:EE:FF", OnSleep: &config.SleepAction{Type: "ssh"}}}}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}

	out := &syncBuffer{ch: make(chan struct{}, 16)}
	cmd := newSetupCommand()
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs([]string{"desktop", "--timeout", "10s"})

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.Execute()
	}()

	baseURL := waitForSetupBaseURL(t, out)
	payload, _ := json.Marshal(setupCallback{
		Hostname: "desktop",
		OS:       "linux",
		Arch:     "amd64",
		Bind:     u.Hostname(),
		Port:     agentPort,
		MAC:      "AA:BB:CC:DD:EE:FF",
	})
	doneResp, err := http.Post(baseURL+"/done", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST /done failed: %v", err)
	}
	doneResp.Body.Close()

	if err := <-errCh; err == nil {
		t.Fatal("expected verification failure")
	}
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	host, _ := saved.FindHost("desktop")
	if host.OnSleep == nil || host.OnSleep.Type != "ssh" {
		t.Fatalf("failed setup modified host: %+v", host.OnSleep)
	}
}
