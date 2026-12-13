package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/tomer/waker/pkg/agentinstall"
	"github.com/tomer/waker/pkg/config"
)

func TestSetupPairsAndPersistsOnlyAfterVerification(t *testing.T) {
	for _, authorized := range []bool{true, false} {
		t.Run(strconv.FormatBool(authorized), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "hosts.yaml")
			pair := filepath.Join(dir, "pair.json")
			oldCfg := cfgFile
			cfgFile = path
			defer func() { cfgFile = oldCfg }()
			token := strings.Repeat("b", 64)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/verify" || r.Method != "GET" {
					t.Error("setup requested suspension")
				}
				if !authorized || r.Header.Get("Authorization") != "Bearer "+token {
					w.WriteHeader(401)
				}
			}))
			defer server.Close()
			u, _ := url.Parse(server.URL)
			port, _ := strconv.Atoi(u.Port())
			cfg := &config.Config{Version: 1, Hosts: []config.HostConfig{{Name: "desktop", IP: u.Hostname(), MAC: "AA:BB:CC:DD:EE:FF", OnSleep: &config.SleepAction{Type: "ssh"}}}}
			if err := cfg.Save(path); err != nil {
				t.Fatal(err)
			}
			if err := agentinstall.WriteConfig(pair, agentinstall.Config{Bind: u.Hostname(), Port: port, Token: token}); err != nil {
				t.Fatal(err)
			}
			cmd := newSetupCommand()
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			cmd.SetArgs([]string{"desktop", "--pair-file", pair})
			err := cmd.Execute()
			if (err == nil) != authorized {
				t.Fatalf("unexpected pairing result: %v", err)
			}
			saved, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			host, _ := saved.FindHost("desktop")
			if !authorized {
				if host.OnSleep.Type != "ssh" {
					t.Fatal("failed pairing changed host")
				}
				return
			}
			if host.OnSleep.Type != "agent" || host.OnSleep.TokenFile == "" || host.OnSleep.Token != "" || host.OnSleep.TokenEnv != "" {
				t.Fatal("pairing did not save credential file reference")
			}
			credential, err := os.ReadFile(host.OnSleep.TokenFile)
			if err != nil || strings.TrimSpace(string(credential)) != token {
				t.Fatal("missing protected credential")
			}
			yaml, _ := os.ReadFile(path)
			if strings.Contains(string(yaml), token) || strings.Contains(output.String(), token) {
				t.Fatal("pairing leaked token")
			}
		})
	}
}

func TestSetupWindowsModeUpdatesParsecCheckAndVerifies(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hosts.yaml")
	oldCfg := cfgFile
	cfgFile = path
	defer func() { cfgFile = oldCfg }()

	credPath := credentialPath(path, "wintop")
	token := strings.Repeat("c", 64)
	if err := agentinstall.WritePrivate(credPath, []byte(token+"\n")); err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/verify" || r.Method != "GET" {
			t.Error("setup requested suspension")
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(401)
			return
		}
		w.WriteHeader(200)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())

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

	cmd := newSetupCommand()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"wintop", "--windows", "--port", strconv.Itoa(port)})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("windows setup failed: %v\n%s", err, output.String())
	}
	if !strings.Contains(output.String(), "powershell -NoProfile -ExecutionPolicy Bypass -EncodedCommand ") {
		t.Fatalf("missing PowerShell one-liner in output:\n%s", output.String())
	}
	if idx := strings.Index(output.String(), "-EncodedCommand "); idx != -1 {
		b64 := strings.Fields(output.String()[idx+len("-EncodedCommand "):])[0]
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(raw)%2 != 0 {
			t.Fatalf("invalid encoded command: %v", err)
		}
		u16 := make([]uint16, len(raw)/2)
		for i := range u16 {
			u16[i] = binary.LittleEndian.Uint16(raw[i*2:])
		}
		decoded := string(utf16.Decode(u16))
		if !strings.Contains(decoded, "Get-Content -Path $sumsPath") {
			t.Fatalf("unexpected checksums parsing in decoded PowerShell:\n%s", decoded)
		}
	}
	if strings.Contains(output.String(), token) {
		t.Fatal("raw token leaked in output")
	}

	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	host, _ := saved.FindHost("wintop")
	if host.OnSleep == nil || host.OnSleep.Type != "agent" || host.OnSleep.Port != port {
		t.Fatalf("unexpected on_sleep: %+v", host.OnSleep)
	}
	if len(host.Checks) != 2 || host.Checks[1].Type != "tcp" || host.Checks[1].Port != port {
		t.Fatalf("expected parsec tcp check updated from 22 to %d, got %+v", port, host.Checks)
	}
}
