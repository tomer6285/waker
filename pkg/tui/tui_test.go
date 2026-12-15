package tui

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/tomer/waker/pkg/config"
	"github.com/tomer/waker/pkg/presence"
	"github.com/tomer/waker/pkg/store"
	"github.com/tomer/waker/pkg/tailscale"
	"github.com/tomer/waker/pkg/wol"
)

type mockTailscaleClient struct {
	isUp      bool
	upCalls   int
	downCalls int
}

func (m *mockTailscaleClient) IsUp(ctx context.Context) (bool, error) {
	return m.isUp, nil
}

func (m *mockTailscaleClient) Up(ctx context.Context) error {
	m.upCalls++
	m.isUp = true
	return nil
}

func (m *mockTailscaleClient) Down(ctx context.Context) error {
	m.downCalls++
	m.isUp = false
	return nil
}

func (m *mockTailscaleClient) Status(ctx context.Context) (*tailscale.Status, error) {
	state := "Stopped"
	ip := ""
	if m.isUp {
		state = "Running"
		ip = "100.64.1.2"
	}
	return &tailscale.Status{
		Installed:    true,
		BinaryPath:   "/usr/local/bin/tailscale",
		BackendState: state,
		IsUp:         m.isUp,
		IP:           ip,
		Version:      "1.98.0",
	}, nil
}

func setupTestModel(t *testing.T, autoTS bool) (Model, *mockTailscaleClient, string) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "hosts.yaml")

	cfg := &config.Config{
		Version: 1,
		Settings: config.SettingsConfig{
			AutoTailscale: autoTS,
		},
		Defaults: config.DefaultsConfig{
			Timeout:      30 * time.Second,
			PollInterval: 15 * time.Second,
			ProbeTimeout: 2 * time.Second,
		},
		Hosts: []config.HostConfig{
			{
				Name: "test-host",
				MAC:  "AA:BB:CC:DD:EE:FF",
				IP:   "192.168.1.10",
			},
		},
	}
	if err := cfg.Save(cfgPath); err != nil {
		t.Fatalf("failed to save config: %v", err)
	}

	st, _ := store.LoadStore(filepath.Join(tmpDir, "state.json"))
	poller := presence.NewPoller(cfg, st)
	mockTS := &mockTailscaleClient{isUp: false}
	tsMgr := tailscale.NewManagerWithClient(mockTS)

	model := NewModelWithTailscale(cfg, st, poller, cfgPath, tsMgr)
	t.Cleanup(model.Close)
	return model, mockTS, cfgPath
}

func TestFormatLastSeen(t *testing.T) {
	for _, tc := range []struct {
		elapsed time.Duration
		want    string
	}{
		{-time.Second, "just now"},
		{0, "just now"},
		{59 * time.Second, "just now"},
		{time.Minute, "1 minute ago"},
		{2*time.Minute + 30*time.Second, "2 minutes ago"},
		{time.Hour, "1 hour ago"},
		{time.Hour + time.Minute, "1 hour 1 minute ago"},
		{24 * time.Hour, "1 day ago"},
		{61*time.Hour + 51*time.Minute + 21*time.Second, "2 days 13 hours ago"},
		{48*time.Hour + 5*time.Minute, "2 days 5 minutes ago"},
	} {
		t.Run(tc.elapsed.String(), func(t *testing.T) {
			if got := formatLastSeen(tc.elapsed); got != tc.want {
				t.Errorf("formatLastSeen(%s) = %q, want %q", tc.elapsed, got, tc.want)
			}
		})
	}
}

func TestSettingsPageNavigationAndToggle(t *testing.T) {
	m, _, cfgPath := setupTestModel(t, false)

	if m.mode != ModeList {
		t.Fatalf("expected initial mode ModeList, got %v", m.mode)
	}

	// Press 's' to enter settings
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = updated.(Model)
	if m.mode != ModeSettings {
		t.Fatalf("expected ModeSettings after pressing 's', got %v", m.mode)
	}
	if cmd == nil {
		t.Fatalf("expected cmd to fetch tailscale status on entering settings")
	}

	// Process status msg
	stMsg := cmd()
	updated, _ = m.Update(stMsg)
	m = updated.(Model)

	// Verify settings view renders
	viewOut := m.View()
	if !strings.Contains(viewOut, "SETTINGS") {
		t.Errorf("expected view to contain 'SETTINGS'")
	}
	if !strings.Contains(viewOut, "Auto-manage Tailscale") {
		t.Errorf("expected view to contain 'Auto-manage Tailscale'")
	}
	if !strings.Contains(viewOut, "Disabled") {
		t.Errorf("expected toggle to show Disabled initially")
	}

	// Press Space to toggle auto-manage to Enabled
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	m = updated.(Model)
	if !m.cfg.Settings.AutoTailscale {
		t.Errorf("expected AutoTailscale to be true after toggle")
	}

	// Verify view now shows Enabled
	viewOut = m.View()
	if !strings.Contains(viewOut, "Enabled") {
		t.Errorf("expected view to show Enabled after toggle")
	}

	// Verify persistence in config file
	reloadedCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("failed to reload config: %v", err)
	}
	if !reloadedCfg.Settings.AutoTailscale {
		t.Errorf("expected AutoTailscale persisted as true")
	}

	// Navigate down with 'j' to setting 1: Sort Online Hosts First
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = updated.(Model)
	if m.settingsFocus != 1 {
		t.Errorf("expected settingsFocus 1, got %d", m.settingsFocus)
	}

	// Toggle Sort Online with Space
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	m = updated.(Model)
	if !m.sortOnline {
		t.Errorf("expected sortOnline to be true after toggle")
	}

	// Navigate down with 'j' to focus 2: Manual Tailscale Button
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = updated.(Model)
	if m.settingsFocus != 2 {
		t.Errorf("expected settingsFocus 2, got %d", m.settingsFocus)
	}

	// Press 's' to return to ModeList
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = updated.(Model)
	if m.mode != ModeList {
		t.Fatalf("expected ModeList after pressing 's' in settings, got %v", m.mode)
	}

	// Press 's' again to go to settings, then 'esc' to return to list
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = updated.(Model)
	if m.mode != ModeSettings {
		t.Fatalf("expected ModeSettings, got %v", m.mode)
	}
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = updated.(Model)
	if m.mode != ModeList {
		t.Fatalf("expected ModeList after esc, got %v", m.mode)
	}
}

func TestSettingsManualConnectDisconnect(t *testing.T) {
	m, mockTS, _ := setupTestModel(t, true)
	// This test exercises manual controls after startup has completed.
	updated, _ := m.Update(tailscaleStartupMsg{})
	m = updated.(Model)

	// Enter settings
	updated, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = updated.(Model)
	stMsg := cmd()
	updated, _ = m.Update(stMsg)
	m = updated.(Model)

	// Press direct hotkey 't' to connect
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'t'}})
	m = updated.(Model)
	if cmd == nil {
		t.Fatalf("expected cmd for tailscaleUpCmd via 't' key")
	}
	resMsg := cmd()
	if mockTS.upCalls != 1 {
		t.Errorf("expected 1 upCall, got %d", mockTS.upCalls)
	}

	// Dispatch action completion
	updated, batchCmd := m.Update(resMsg)
	m = updated.(Model)
	if !strings.Contains(m.settingsMsg, "connected") {
		t.Errorf("expected success msg, got: %s", m.settingsMsg)
	}
	if batchCmd == nil {
		t.Fatalf("expected batchCmd after action completed")
	}
}

func TestHelpViewIncludesSettings(t *testing.T) {
	m, _, _ := setupTestModel(t, false)

	// Press '?'
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	m = updated.(Model)
	if m.mode != ModeHelp {
		t.Fatalf("expected ModeHelp, got %v", m.mode)
	}

	view := m.View()
	if !strings.Contains(view, "s              Open settings page") {
		t.Errorf("expected help view to contain settings keybinding description")
	}
}

func TestFormNicknameAndHostname(t *testing.T) {
	m, _, cfgPath := setupTestModel(t, false)

	// Press 'a' to open Add Host form
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = updated.(Model)
	if m.mode != ModeForm {
		t.Fatalf("expected ModeForm after pressing 'a', got %v", m.mode)
	}

	// Check form render output contains "Nickname *"
	view := m.View()
	if !strings.Contains(view, "Nickname *") {
		t.Errorf("expected form view to contain 'Nickname *', got: %s", view)
	}
	if !strings.Contains(view, "IP / Hostname") {
		t.Errorf("expected form view to contain 'IP / Hostname', got: %s", view)
	}
	for _, idx := range []int{5, 10} {
		if rendered := m.formInputs[idx].View(); !strings.Contains(rendered, "22") {
			t.Errorf("expected SSH port field %d to display default 22, got %q", idx, rendered)
		}
	}

	// Attempt submitting with empty name -> verify error "Nickname is required"
	m.formFocus = 13 // Save button
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	if m.mode != ModeForm {
		t.Fatalf("expected to remain in ModeForm on validation error")
	}
	if m.formErrorMsg != "Nickname is required" {
		t.Errorf("expected 'Nickname is required', got %q", m.formErrorMsg)
	}

	// Set valid nickname, MAC, and hostname in IP/Hostname field
	m.formInputs[0].SetValue("my-pc")
	m.formInputs[1].SetValue("11:22:33:44:55:66")
	m.formInputs[2].SetValue("my-pc.tailnet.ts.net")

	// Submit form
	m.formFocus = 13 // Save button
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	m = updated.(Model)
	if m.mode != ModeList {
		t.Fatalf("expected ModeList after successful save, got %v (error: %s)", m.mode, m.formErrorMsg)
	}

	// Verify host was saved with hostname in config
	reloaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("failed to reload config: %v", err)
	}
	savedHost, err := reloaded.FindHost("my-pc")
	if err != nil {
		t.Fatalf("FindHost my-pc failed: %v", err)
	}
	if savedHost.IP != "my-pc.tailnet.ts.net" {
		t.Errorf("expected saved hostname 'my-pc.tailnet.ts.net', got %s", savedHost.IP)
	}
}

func TestFormHAndLKeysInput(t *testing.T) {
	m, _, _ := setupTestModel(t, false)

	// Press 'a' to open Add Host form
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	m = updated.(Model)
	if m.mode != ModeForm {
		t.Fatalf("expected ModeForm, got %v", m.mode)
	}

	// m.formFocus is 0 (Nickname)
	// Type "hello" into Nickname
	for _, r := range "hello" {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(Model)
	}
	if got := m.formInputs[0].Value(); got != "hello" {
		t.Errorf("expected Nickname field to be 'hello', got %q", got)
	}

	// Move focus to IP / Hostname (focus 2)
	m.formFocus = 2
	m.applyFormFocus()

	// Type "host.local" into Hostname
	for _, r := range "host.local" {
		updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		m = updated.(Model)
	}
	if got := m.formInputs[2].Value(); got != "host.local" {
		t.Errorf("expected Hostname field to be 'host.local', got %q", got)
	}

	// Test cursor navigation (left/right) in input field
	// Current cursor in Hostname is at position 10 (end)
	// Press KeyLeft twice
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	m = updated.(Model)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	m = updated.(Model)
	if pos := m.formInputs[2].Position(); pos != 8 {
		t.Errorf("expected cursor position 8 after 2 KeyLeft, got %d", pos)
	}

	// Test selector navigation with h/l when not on text input
	// Focus 4: Connect Type
	m.formFocus = 4
	m.applyFormFocus()
	m.formConnTypeIdx = 0
	// Press 'l' -> should increment formConnTypeIdx
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	m = updated.(Model)
	if m.formConnTypeIdx != 1 {
		t.Errorf("expected formConnTypeIdx == 1 after 'l', got %d", m.formConnTypeIdx)
	}
	// Press 'h' -> should decrement formConnTypeIdx
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}})
	m = updated.(Model)
	if m.formConnTypeIdx != 0 {
		t.Errorf("expected formConnTypeIdx == 0 after 'h', got %d", m.formConnTypeIdx)
	}

	// Test buttons navigation with h/l
	m.formFocus = 13 // Save button
	m.applyFormFocus()
	// Press 'l' -> should move to Cancel button (10)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'l'}})
	m = updated.(Model)
	if m.formFocus != 14 {
		t.Errorf("expected formFocus == 10 after 'l' on Save button, got %d", m.formFocus)
	}
	// Press 'h' -> should move back to Save button (9)
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'h'}})
	m = updated.(Model)
	if m.formFocus != 13 {
		t.Errorf("expected formFocus == 9 after 'h' on Cancel button, got %d", m.formFocus)
	}
}

func TestFormPreservesRemoteSettings(t *testing.T) {
	m, _, _ := setupTestModel(t, false)
	host := m.cfg.Hosts[0]
	host.Relay = &wol.RelayConfig{Host: "home-pi", User: "pi", Port: 2222, SourceIP: "192.168.1.2", Args: []string{"-i", "/relay/key"}}
	host.SSH = &config.SSHConfig{User: "user", Port: 2223, Args: []string{"-i", "/target/key"}}
	host.Checks = []config.CheckConfig{{Type: "tcp", Port: 2223}}
	host.OnConnect = &config.ConnectAction{Type: "ssh"}
	host.OnSleep = &config.SleepAction{Type: "agent", Port: 9876, TokenEnv: "MY_TOKEN", Token: "existing-token"}
	m.initFormInputs(&host)
	edited, err := m.parseFormHost()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(host.Relay, edited.Relay) || !reflect.DeepEqual(host.SSH, edited.SSH) || !reflect.DeepEqual(host.OnSleep, edited.OnSleep) || !reflect.DeepEqual(host.Checks, edited.Checks) {
		t.Fatalf("remote settings lost: %+v", edited)
	}
	m.formInputs[8].SetValue("new-relay")
	edited, err = m.parseFormHost()
	if err != nil {
		t.Fatal(err)
	}
	if edited.Relay.Host != "new-relay" || host.Relay.Host != "home-pi" {
		t.Fatal("editing mutated original relay")
	}
}

func TestWakeConnectReportsRelayFailure(t *testing.T) {
	m, _, _ := setupTestModel(t, false)
	h := &config.HostConfig{Name: "offline", MAC: "AA:BB:CC:DD:EE:FF", IP: "127.0.0.1", Checks: []config.CheckConfig{{Type: "tcp", Port: 1}}, Relay: &wol.RelayConfig{Host: "-invalid"}}
	msg := m.wakeAndConnectHostCmd(h)()
	if !strings.Contains(string(msg.(LogMsg)), "Wake failed") {
		t.Fatalf("relay error swallowed: %v", msg)
	}
	if got := m.poller.Get("test-host"); got.Status == presence.StatusWaking {
		t.Fatal("failed delivery marked waking")
	}
}

func TestWakeConfirmation(t *testing.T) {
	for _, action := range []struct {
		name    string
		key     tea.KeyMsg
		connect bool
		prompt  string
	}{
		{"wake", tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'w'}}, false, "wake host 'test-host'"},
		{"wake and connect", tea.KeyMsg{Type: tea.KeyEnter}, true, "wake and connect to host 'test-host'"},
	} {
		t.Run(action.name, func(t *testing.T) {
			for _, response := range []tea.KeyMsg{
				{Type: tea.KeyRunes, Runes: []rune{'y'}},
				{Type: tea.KeyEnter},
				{Type: tea.KeyRunes, Runes: []rune{'n'}},
				{Type: tea.KeyEsc},
				{Type: tea.KeyRunes, Runes: []rune{'q'}},
			} {
				t.Run(response.String(), func(t *testing.T) {
					m, _, _ := setupTestModel(t, false)
					// Fail delivery locally so confirmed commands cannot send a packet or wait.
					m.cfg.Hosts[0].IP = "127.0.0.1"
					m.cfg.Hosts[0].Checks = []config.CheckConfig{{Type: "tcp", Port: 1}}
					m.cfg.Hosts[0].Relay = &wol.RelayConfig{Host: "-invalid"}
					updated, cmd := m.Update(action.key)
					m = updated.(Model)
					if cmd != nil || m.confirmWakeHost == nil || m.confirmWakeConnect != action.connect {
						t.Fatal("action must wait for confirmation")
					}
					if view := m.View(); !strings.Contains(view, "Are you sure") || !strings.Contains(view, action.prompt) {
						t.Fatalf("missing confirmation prompt: %s", view)
					}
					// Navigation must not change the target while the dialog is open.
					updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyDown})
					m = updated.(Model)
					if cmd != nil || m.confirmWakeHost == nil || m.cursor != 0 {
						t.Fatal("confirmation did not block navigation")
					}
					updated, cmd = m.Update(response)
					m = updated.(Model)
					if m.confirmWakeHost != nil || m.confirmWakeConnect {
						t.Fatal("confirmation state was not cleared")
					}
					confirmed := response.String() == "y" || response.Type == tea.KeyEnter
					if !confirmed {
						if cmd != nil {
							t.Fatal("canceling must not execute an action")
						}
						return
					}
					if cmd == nil {
						t.Fatal("confirming must execute an action")
					}
					msg := cmd()
					if action.connect {
						if log, ok := msg.(LogMsg); !ok || !strings.Contains(string(log), "Wake failed") {
							t.Fatalf("expected wake-and-connect command, got %v", msg)
						}
					} else if result, ok := msg.(WakeCompletedMsg); !ok || result.HostName != "test-host" || result.Err == nil {
						t.Fatalf("expected wake-only command, got %v", msg)
					}
				})
			}
		})
	}
}

func TestRelayFieldsRemainVisibleInSmallTerminal(t *testing.T) {
	m, _, _ := setupTestModel(t, false)
	m.initFormInputs(nil)
	m.formFocus = 10
	m.applyFormFocus()
	view := m.viewForm()
	if !strings.Contains(view, "Relay host") {
		t.Fatal("focused relay field is offscreen")
	}
	if lipgloss.Height(view) > m.height {
		t.Fatalf("form exceeds terminal: %d > %d", lipgloss.Height(view), m.height)
	}
	m.formFocus = 13
	view = m.viewForm()
	if !strings.Contains(view, "Save Host") {
		t.Fatal("save control is offscreen")
	}
}

func TestInitialPresenceRefresh(t *testing.T) {
	m, _, _ := setupTestModel(t, false)
	// No checks are needed for this test; the initial poll still saves and updates status.
	m.cfg.Hosts[0].IP = ""
	initialView := m.View()
	if !strings.Contains(initialView, "Checking hosts...") {
		t.Fatal("initial view must show loading screen while probing hosts")
	}
	if strings.Contains(initialView, "test-host") {
		t.Fatal("initial view must not show stale host status while probing hosts")
	}
	cmds := m.Init()().(tea.BatchMsg)
	if len(cmds) != 4 {
		t.Fatalf("expected spinner, initial poll, timer and Tailscale status; got %d commands", len(cmds))
	}
	msg, ok := cmds[1]().(StatusUpdateMsg)
	if !ok || len(msg) != 1 {
		t.Fatalf("initial poll did not return host status: %#v", msg)
	}
	updated, _ := m.Update(msg)
	m = updated.(Model)
	if m.refreshing || strings.Contains(m.View(), "Checking hosts...") {
		t.Fatal("loading screen remained after initial poll")
	}
	if !strings.Contains(m.View(), "test-host") {
		t.Fatal("host list did not appear after initial poll")
	}
}

func TestTailscaleStartupGatesHostsAndSupportsRetry(t *testing.T) {
	m, client, _ := setupTestModel(t, true)
	if !strings.Contains(m.View(), "Waiting for Tailscale") {
		t.Fatal("missing connection screen")
	}
	if cmds := m.Init()().(tea.BatchMsg); len(cmds) != 2 {
		t.Fatalf("startup should only spin and connect; got %d commands", len(cmds))
	}
	for _, key := range []rune{'w', 'c', 's', 'r'} {
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{key}})
		if cmd != nil {
			t.Fatalf("key %c started work before connection", key)
		}
	}
	updated, cmd := m.Update(tailscaleStartupMsg{err: errors.New("daemon unavailable")})
	m = updated.(Model)
	if cmd != nil || !strings.Contains(m.View(), "daemon unavailable") || !strings.Contains(m.View(), "[r] Retry") {
		t.Fatal("startup error must remain visible with retry")
	}
	updated, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	m = updated.(Model)
	if !m.tsStarting || cmd == nil {
		t.Fatal("retry did not restart connection")
	}
	updated, cmd = m.Update(cmd())
	m = updated.(Model)
	if client.upCalls != 1 || m.tsStarting || m.tsStartupErr != nil {
		t.Fatal("retry did not connect")
	}
	if !strings.Contains(m.View(), "Checking hosts...") {
		t.Fatal("host list should refresh after connection")
	}
	if cmds := cmd().(tea.BatchMsg); len(cmds) != 3 {
		t.Fatal("connection should start polling, timer and status refresh")
	}
}

type waitingTailscaleClient struct {
	mockTailscaleClient
	started chan struct{}
}

func (c *waitingTailscaleClient) IsUp(ctx context.Context) (bool, error) {
	close(c.started)
	<-ctx.Done()
	return false, ctx.Err()
}

func TestQuitCancelsTailscaleStartup(t *testing.T) {
	m, _, _ := setupTestModel(t, true)
	client := &waitingTailscaleClient{started: make(chan struct{})}
	m.tsMgr = tailscale.NewManagerWithClient(client)
	done := make(chan tea.Msg, 1)
	go func() { done <- m.startTailscaleCmd()() }()
	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("startup did not begin")
	}
	_, quit := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if _, ok := quit().(tea.QuitMsg); !ok {
		t.Fatal("q did not quit")
	}
	select {
	case msg := <-done:
		if !errors.Is(msg.(tailscaleStartupMsg).err, context.Canceled) {
			t.Fatalf("expected canceled startup, got %#v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("quit did not cancel startup")
	}
}

func TestFormPreservesSetupCredentialAndAllowsEnvOverride(t *testing.T) {
	m, _, _ := setupTestModel(t, false)
	host := m.cfg.Hosts[0]
	host.OnSleep = &config.SleepAction{Type: "agent", Port: 9876, TokenFile: "/private/managed.token"}
	m.initFormInputs(&host)
	edited, err := m.parseFormHost()
	if err != nil {
		t.Fatal(err)
	}
	if edited.OnSleep.TokenFile != host.OnSleep.TokenFile || edited.OnSleep.TokenEnv != "" {
		t.Fatal("editing a paired host changed its credentials")
	}
	m.formInputs[7].SetValue("MY_AGENT_TOKEN")
	edited, err = m.parseFormHost()
	if err != nil {
		t.Fatal(err)
	}
	if edited.OnSleep.TokenFile != "" || edited.OnSleep.TokenEnv != "MY_AGENT_TOKEN" {
		t.Fatal("explicit env override did not replace managed credential reference")
	}
}

func TestSleepCommandStatus(t *testing.T) {
	for _, tc := range []struct {
		command string
		want    presence.Status
	}{
		{"true", presence.StatusSleeping},
		{"false", presence.StatusUnknown},
	} {
		t.Run(tc.command, func(t *testing.T) {
			m, _, _ := setupTestModel(t, false)
			m.cfg.Hosts[0].OnSleep = &config.SleepAction{Type: "custom", Run: tc.command}
			msg := m.sleepHostCmd("test-host")().(SleepCompletedMsg)
			if (msg.Err == nil) != (tc.want == presence.StatusSleeping) {
				t.Fatalf("unexpected sleep result: %v", msg.Err)
			}
			if got := m.poller.Get("test-host").Status; got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
			if tc.want == presence.StatusSleeping && !strings.Contains(m.viewListAndDetail(), "sleeping…") {
				t.Fatal("missing sleeping status in host list")
			}
		})
	}
}

func TestReorderHostsWithShiftArrows(t *testing.T) {
	m, _, cfgPath := setupTestModel(t, false)
	m.cfg.Hosts = []config.HostConfig{
		{Name: "alpha", MAC: "AA:BB:CC:DD:EE:01", IP: "192.168.1.11"},
		{Name: "beta", MAC: "AA:BB:CC:DD:EE:02", IP: "192.168.1.12"},
		{Name: "gamma", MAC: "AA:BB:CC:DD:EE:03", IP: "192.168.1.13"},
	}
	if err := m.cfg.Save(cfgPath); err != nil {
		t.Fatalf("failed to save initial config: %v", err)
	}

	// Shift+Up at top boundary is a no-op.
	updated, _ := m.Update(tea.KeyMsg{Type: tea.KeyShiftUp})
	m = updated.(Model)
	if m.cursor != 0 || m.cfg.Hosts[0].Name != "alpha" {
		t.Fatalf("unexpected state after Shift+Up at top: cursor=%d first=%s", m.cursor, m.cfg.Hosts[0].Name)
	}

	// Shift+Down moves alpha to index 1 and keeps it selected.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftDown})
	m = updated.(Model)
	if m.cursor != 1 {
		t.Fatalf("expected cursor 1 after Shift+Down, got %d", m.cursor)
	}
	if m.cfg.Hosts[0].Name != "beta" || m.cfg.Hosts[1].Name != "alpha" || m.cfg.Hosts[2].Name != "gamma" {
		t.Fatalf("unexpected host order after Shift+Down: %+v", m.cfg.Hosts)
	}

	// Verify order persisted to disk.
	reloaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("failed to reload config: %v", err)
	}
	if reloaded.Hosts[0].Name != "beta" || reloaded.Hosts[1].Name != "alpha" || reloaded.Hosts[2].Name != "gamma" {
		t.Fatalf("persisted order mismatch: %+v", reloaded.Hosts)
	}

	// Shift+Down again moves alpha to index 2.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftDown})
	m = updated.(Model)
	if m.cursor != 2 || m.cfg.Hosts[2].Name != "alpha" {
		t.Fatalf("expected alpha at index 2, got cursor=%d order=%+v", m.cursor, m.cfg.Hosts)
	}

	// Shift+Down at bottom boundary is a no-op.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftDown})
	m = updated.(Model)
	if m.cursor != 2 || m.cfg.Hosts[2].Name != "alpha" {
		t.Fatalf("unexpected state after Shift+Down at bottom: cursor=%d order=%+v", m.cursor, m.cfg.Hosts)
	}

	// Shift+Up moves alpha back to index 1.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftUp})
	m = updated.(Model)
	if m.cursor != 1 || m.cfg.Hosts[1].Name != "alpha" {
		t.Fatalf("expected alpha at index 1 after Shift+Up, got cursor=%d order=%+v", m.cursor, m.cfg.Hosts)
	}

	// Reordering is blocked while sortOnline is enabled.
	m.sortOnline = true
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftUp})
	m = updated.(Model)
	if m.cursor != 1 || m.cfg.Hosts[1].Name != "alpha" {
		t.Fatalf("expected no reorder when sortOnline is enabled")
	}
	m.sortOnline = false

	// Reordering is blocked while a filter is active.
	m.filterText = "alpha"
	m.cursor = 0
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyShiftDown})
	m = updated.(Model)
	if m.cfg.Hosts[1].Name != "alpha" {
		t.Fatalf("expected no reorder while filter is active")
	}
}

func TestFooterHotkeysWrapToWidth(t *testing.T) {
	m, _, _ := setupTestModel(t, false)
	m.width = 80
	out := m.viewListAndDetail()

	for _, item := range []string{
		"[Enter] Wake/Connect",
		"[Shift+↑/↓] Move",
		"[d] Delete",
		"[r] Refresh",
	} {
		if !strings.Contains(out, item) {
			t.Fatalf("expected footer to contain %q intact, got:\n%s", item, out)
		}
	}

	for _, line := range strings.Split(out, "\n") {
		if lipgloss.Width(line) > m.width {
			t.Fatalf("line exceeds width %d (got %d): %q", m.width, lipgloss.Width(line), line)
		}
	}
}
