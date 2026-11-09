package sessiond

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestDuplicateDaemonCannotReplaceLiveSocket(t *testing.T) {
	s, socket, done, cancel := startTestServer(t)
	defer func() { cancel(); <-done; s.ClosePanes() }()
	before, err := os.Stat(socket)
	if err != nil {
		t.Fatal(err)
	}
	release, err := lockSocket(socket)
	if err == nil {
		release()
		t.Fatal("duplicate lock accepted")
	}
	after, err := os.Stat(socket)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("live socket replaced")
	}
	c := dialMust(t, socket)
	writeControlMust(t, c, &Message{Type: TypeListWorkspaces})
	readControlUntil(t, c, TypeWorkspaceList)
}

func TestRecoveryRestoresFreshShellWithoutCommandExecution(t *testing.T) {
	s, socket, done, cancel := startTestServer(t)
	c := dialMust(t, socket)
	writeControlMust(t, c, &Message{Type: TypeCreateWorkspace, Name: "Recovery"})
	created := readControlUntil(t, c, TypeWorkspaceCreated)
	writeControlMust(t, c, &Message{Type: TypeAttach, WorkspaceID: created.WorkspaceID})
	readControlUntil(t, c, TypeComposition)
	writeControlMust(t, c, &Message{Type: TypeCreatePane, Cmd: []string{"cat"}})
	pane := readControlUntil(t, c, TypePaneAdded)
	writeControlMust(t, c, &Message{Type: TypeRenamePane, PaneID: pane.PaneID, Name: "Named shell"})
	readControlUntil(t, c, TypeOK)
	state := filepath.Join(t.TempDir(), "recovery.json")
	if err := s.Save(state); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("cmd")) || bytes.Contains(raw, []byte("cat")) {
		t.Fatal("snapshot persisted executable command")
	}
	st, _ := os.Stat(state)
	if st.Mode().Perm() != 0600 {
		t.Fatal("recovery file permissions")
	}
	cancel()
	<-done
	s.ClosePanes()
	fresh, err := NewServer(filepath.Join(t.TempDir(), "run", "sessiond.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if err = fresh.Restore(state); err != nil {
		t.Fatal(err)
	}
	if len(fresh.reg.List()) != 0 {
		t.Fatal("restore spawned processes before socket ownership")
	}
	if err = fresh.restoreShells(); err != nil {
		t.Fatal(err)
	}
	defer fresh.ClosePanes()
	found := false
	for _, ws := range fresh.reg.snapshotView() {
		for _, p := range ws.Panes {
			if p.Info().Title == "Named shell" {
				found = true
				if p.cmd.Args[0] == "cat" {
					t.Fatal("resumed saved command")
				}
			}
		}
	}
	if !found {
		t.Fatal("missing restored shell")
	}
}

func TestRecoveryEncodesEmptyListsAsArrays(t *testing.T) {
	s, socket, done, cancel := startTestServer(t)
	defer func() { cancel(); <-done; s.ClosePanes() }()
	// The cold-start default workspace exists with no panes.
	c := dialMust(t, socket)
	writeControlMust(t, c, &Message{Type: TypeListWorkspaces})
	readControlUntil(t, c, TypeWorkspaceList)
	path := filepath.Join(t.TempDir(), "recovery.json")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Workspaces []struct {
			Panes   json.RawMessage `json:"panes"`
			Layouts json.RawMessage `json:"layouts"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Workspaces) == 0 {
		t.Fatalf("no workspaces saved: %s", raw)
	}
	for _, ws := range state.Workspaces {
		if string(ws.Panes) != "[]" || string(ws.Layouts) != "{}" {
			t.Fatalf("empty workspace lists must be [] and {}: %s", raw)
		}
	}
	restored, _ := NewServer("not-started")
	if err := restored.Restore(path); err != nil {
		t.Fatal(err)
	}
}

func TestUnstartedDaemonCannotOverwriteRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	s, _ := NewServer("not-started")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "original" {
		t.Fatal("overwrote recovery before acquiring socket")
	}
}

func TestFrameAllocationBound(t *testing.T) {
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], 1<<30)
	if _, _, err := ReadFrame(bytes.NewReader(hdr[:])); err == nil {
		t.Fatal("oversized frame accepted")
	}
}

func TestPaneDimensionsBound(t *testing.T) {
	if _, err := NewPane(1, nil, 100000, 24, nil, nil, nil, nil, ""); err == nil {
		t.Fatal("oversized PTY accepted")
	}
}
