package sessiond

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lifecycleResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("lifecycle did not finish")
		return nil
	}
}

func TestLifecycleOwnershipThroughSaveAndCleanup(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "run", "sessiond.sock")
	state := filepath.Join(t.TempDir(), "state.json")
	s, _ := NewServer(socket)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.ListenAndServeRecovery(ctx, state) }()
	waitForSocket(t, socket)
	c := dialMust(t, socket)
	writeControlMust(t, c, &Message{Type: TypeListWorkspaces})
	readControlUntil(t, c, TypeWorkspaceList) // serving/started barrier
	ws := s.reg.List()[0].WorkspaceID
	cleanupDone := make(chan struct{})
	p := &Pane{LocalID: 1, cols: 80, rows: 24, readDone: cleanupDone}
	p.SetTitle("latest explicit name")
	s.reg.PutPane(ws, p)
	s.saveMu.Lock() // final save cannot pass this barrier
	cancel()
	// EOF proves Serve has stopped connections; final Save is still blocked.
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var b [1]byte
	if _, err := c.Read(b[:]); err == nil {
		t.Fatal("expected closed connection")
	}
	invalidState := filepath.Join(t.TempDir(), "invalid.json")
	if err := os.WriteFile(invalidState, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	assertLost := func() {
		t.Helper()
		for _, path := range []string{state, invalidState} {
			other, _ := NewServer(socket)
			if err := other.ListenAndServeRecovery(context.Background(), path); err == nil || !strings.Contains(err.Error(), "already running") {
				t.Fatalf("ownership (must precede recovery parsing): %v", err)
			}
			if other.recovery != nil || len(other.reg.List()) != 0 {
				t.Fatal("loser loaded recovery or spawned shells")
			}
		}
	}
	assertLost()
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("save passed barrier: %v", err)
	}
	s.saveMu.Unlock()
	// File appearance establishes completed atomic final publication.
	waitForSocket(t, state)
	assertLost() // cleanup is held by readDone, even after final save
	close(cleanupDone)
	if err := lifecycleResult(t, done); err != nil {
		t.Fatal(err)
	}
	release, err := lockSocket(socket)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	replacement, _ := NewServer(socket)
	if err := replacement.Restore(state); err != nil {
		t.Fatal(err)
	}
	if got := replacement.recovery.Workspaces[0].Panes[0]; got.Title != "latest explicit name" || !got.TitleExplicit {
		t.Fatalf("stale recovery: %+v", got)
	}
}

func TestLifecycleStartupAndSaveErrorsReleaseOwnership(t *testing.T) {
	for _, scenario := range []string{"invalid-recovery", "listen-failure", "restore-shell-failure", "final-save"} {
		t.Run(scenario, func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "run", "sessiond.sock")
			state := filepath.Join(t.TempDir(), "state.json")
			s, _ := NewServer(socket)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch scenario {
			case "invalid-recovery":
				if err := os.WriteFile(state, []byte("invalid"), 0600); err != nil {
					t.Fatal(err)
				}
			case "listen-failure":
				// The lock file fits NAME_MAX, but the Unix socket address is too long.
				socket = filepath.Join(filepath.Dir(socket), strings.Repeat("s", 110))
				s.socket = socket
			case "restore-shell-failure":
				t.Setenv("SHELL", "/nonexistent/session-lifecycle-shell")
				b, _ := json.Marshal(recoveryState{Version: 1, Workspaces: []recoveryWorkspace{{Panes: []recoveryPane{{Cols: 80, Rows: 24}}}}})
				if err := os.WriteFile(state, b, 0600); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- s.ListenAndServeRecovery(ctx, state) }()
			if scenario == "final-save" {
				waitForSocket(t, socket)
				c := dialMust(t, socket)
				writeControlMust(t, c, &Message{Type: TypeListWorkspaces})
				readControlUntil(t, c, TypeWorkspaceList)
				if err := os.Mkdir(state, 0700); err != nil {
					t.Fatal(err)
				}
				cancel()
			}
			if err := lifecycleResult(t, done); err == nil {
				t.Fatal("expected lifecycle error")
			}
			release, err := lockSocket(socket)
			if err != nil {
				t.Fatal(err)
			}
			release()
		})
	}
}

type lifecycleFailListener struct{ net.Listener }

func (l lifecycleFailListener) Accept() (net.Conn, error) { return nil, errors.New("accept failure") }

func TestLifecycleServeAcceptFailureStopsWorkers(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "sessiond.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := NewServer(socket)
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), lifecycleFailListener{ln}) }()
	if err := lifecycleResult(t, done); err == nil {
		t.Fatal("missing accept error")
	}
}

func TestLifecycleRestoredPromptAndRename(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	home := t.TempDir()
	t.Setenv("HOME", home)
	cwd := filepath.Join(home, "project")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "run", "sessiond.sock")
	state := filepath.Join(t.TempDir(), "state.json")
	saved := recoveryState{Version: 1, Workspaces: []recoveryWorkspace{{Name: "restored", Panes: []recoveryPane{{Cwd: cwd, Cols: 80, Rows: 24}}}}}
	b, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, b, 0600); err != nil {
		t.Fatal(err)
	}
	s, _ := NewServer(socket)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ListenAndServeRecovery(ctx, state) }()
	defer func() {
		cancel()
		if err := lifecycleResult(t, done); err != nil {
			t.Error(err)
		}
	}()
	waitForSocket(t, socket)
	c := dialMust(t, socket)
	writeControlMust(t, c, &Message{Type: TypeListWorkspaces})
	readControlUntil(t, c, TypeWorkspaceList)
	var wsID string
	var p *Pane
	for _, ws := range s.reg.snapshotView() {
		if ws.Name == "restored" {
			wsID = ws.ID
			p = ws.Panes[0]
		}
	}
	if p == nil {
		t.Fatal("missing restored pane")
	}
	writeControlMust(t, c, &Message{Type: TypeAttach, WorkspaceID: wsID})
	readControlUntil(t, c, TypeComposition)
	if _, err := p.Write([]byte("cd '" + home + "'; printf '\\033]133;D;7\\007'\n")); err != nil {
		t.Fatal(err)
	}
	if m := readControlUntil(t, c, TypePaneRenamed); m.Name != "~" {
		t.Fatalf("home title: %+v", m)
	}
	if m := readControlUntil(t, c, TypeShellPrompt); m.ExitCode != 7 || m.PaneID != p.LocalID || m.WorkspaceID != wsID {
		t.Fatalf("prompt: %+v", m)
	}
	if _, err := p.Write([]byte("cd '" + cwd + "'; printf '\\033]133;D;8\\007'\n")); err != nil {
		t.Fatal(err)
	}
	if m := readControlUntil(t, c, TypePaneRenamed); m.Name != "project" {
		t.Fatalf("cwd title: %+v", m)
	}
	readControlUntil(t, c, TypeShellPrompt)
	// Queue a prompt behind the registration barrier, perform a real protocol
	// rename, then let the overlapping automatic update finish.
	ready := make(chan struct{})
	promptDone := make(chan struct{})
	go func() { s.promptCallback(wsID, ready)(p.LocalID, &Message{Type: TypeShellPrompt}); close(promptDone) }()
	writeControlMust(t, c, &Message{Type: TypeRenamePane, PaneID: p.LocalID, Name: "owner name"})
	readControlUntil(t, c, TypeOK)
	if m := readControlUntil(t, c, TypePaneRenamed); m.Name != "owner name" {
		t.Fatal(m)
	}
	close(ready)
	readControlUntil(t, c, TypeShellPrompt)
	<-promptDone
	if p.SetDefaultTitle("stale computed cwd") || p.Info().Title != "owner name" || !p.TitleExplicit() {
		t.Fatal("explicit title overwritten")
	}
	if err := s.Save(state); err != nil {
		t.Fatal(err)
	}
	fresh, _ := NewServer("unused")
	if err := fresh.Restore(state); err != nil {
		t.Fatal(err)
	}
	for _, ws := range fresh.recovery.Workspaces {
		if ws.Name == "restored" {
			if got := ws.Panes[0]; got.Title != "owner name" || !got.TitleExplicit {
				t.Fatalf("rename lost in recovery: %+v", got)
			}
			return
		}
	}
	t.Fatal("missing recovery workspace")
}
