package sessiond

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

type recoveryState struct {
	Version    int                 `json:"version"`
	Workspaces []recoveryWorkspace `json:"workspaces"`
}
type recoveryWorkspace struct {
	Name    string            `json:"name"`
	Theme   string            `json:"theme,omitempty"`
	Layouts map[string]string `json:"layouts"`
	Panes   []recoveryPane    `json:"panes"`
}
type recoveryPane struct {
	Title         string `json:"title,omitempty"`
	TitleExplicit bool   `json:"titleExplicit,omitempty"`
	Cwd           string `json:"cwd"`
	Cols          int    `json:"cols"`
	Rows          int    `json:"rows"`
}

func (s *Server) Save(path string) error {
	if !s.started.Load() {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	// Lists are always encoded as JSON arrays: the cold-start default workspace
	// legitimately has no panes, and a nil slice would be written as null.
	views := s.reg.snapshotView()
	state := recoveryState{Version: 1, Workspaces: make([]recoveryWorkspace, 0, len(views))}
	for _, ws := range views {
		w := recoveryWorkspace{Name: ws.Name, Theme: ws.Theme, Layouts: ws.Layout, Panes: make([]recoveryPane, 0, len(ws.Panes))}
		for _, p := range ws.Panes {
			// Capture the title and its ownership in the same pane snapshot.
			p.mu.Lock()
			cols, rows, title, explicit := p.cols, p.rows, p.Title, p.titleExplicit
			p.mu.Unlock()
			cwd, _, _ := foregroundCwdArgv(p.activitySnapshot().pid)
			name := ""
			if explicit {
				name = title
			}
			w.Panes = append(w.Panes, recoveryPane{Title: name, TitleExplicit: explicit, Cwd: cwd, Cols: cols, Rows: rows})
		}
		state.Workspaces = append(state.Workspaces, w)
	}
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(b) > 1<<20 {
		return errors.New("recovery state exceeds 1 MiB")
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".term-relay-recovery-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *Server) Restore(path string) error {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(b) > 1<<20 {
		return errors.New("recovery file exceeds 1 MiB")
	}
	var state recoveryState
	if err = json.Unmarshal(b, &state); err != nil {
		return err
	}
	if state.Version != 1 || len(state.Workspaces) > 100 {
		return errors.New("invalid recovery state")
	}
	for _, ws := range state.Workspaces {
		if len(ws.Panes) > 100 || len(ws.Name) > 200 {
			return errors.New("invalid recovery workspace")
		}
		for _, p := range ws.Panes {
			if p.Cols < 2 || p.Cols > 500 || p.Rows < 1 || p.Rows > 200 {
				return errors.New("invalid recovery terminal size")
			}
		}
	}
	s.recovery = &state
	return nil
}

func (s *Server) restoreShells() error {
	if s.recovery == nil {
		return nil
	}
	for _, ws := range s.recovery.Workspaces {
		id := s.reg.AddWorkspace(ws.Name, "")
		if ValidTheme(ws.Theme) {
			s.reg.SetTheme(id, ws.Theme)
		}
		for key, value := range ws.Layouts {
			s.reg.SaveLayout(id, key, value)
		}
		for _, saved := range ws.Panes {
			if saved.Cwd != "" {
				if st, err := os.Stat(saved.Cwd); err != nil || !st.IsDir() {
					saved.Cwd = ""
				}
			}
			localID, _ := s.reg.AllocPaneID(id)
			ready := make(chan struct{})
			theme := DefaultTheme
			if ValidTheme(ws.Theme) {
				theme = ws.Theme
			}
			p, err := newPane(localID, nil, saved.Cols, saved.Rows, nil, nil,
				func(n, code int, ms int64) { <-ready; s.handlePaneExit(id, n, code, ms) }, s.promptCallback(id, ready), saved.Cwd,
				theme,
				func(data []byte, commit func()) { <-ready; s.publishOutput(id, localID, data, commit) })
			if err != nil {
				close(ready)
				s.ClosePanes()
				return fmt.Errorf("restore shell: %w", err)
			}
			if saved.TitleExplicit || (saved.Title != "" && saved.Title != filepath.Base(filepath.Clean(saved.Cwd)) && saved.Title != "~") {
				p.SetTitle(saved.Title)
			} else {
				p.SetDefaultTitle(paneDirectoryName(p))
			}
			s.reg.PutPane(id, p)
			close(ready)
		}
	}
	s.recovery = nil
	return nil
}
