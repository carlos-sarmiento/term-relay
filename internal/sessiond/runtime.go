//go:build unix

package sessiond

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// lockSocket refuses shared/symlink directories and duplicate daemons. It
// holds the lock for the daemon lifetime, including shutdown.
func lockSocket(path string) (func(), error) {
	dir := filepath.Dir(path)
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.IsDir() || st.Mode().Perm() != 0700 || int(stat.Uid) != os.Getuid() {
		return nil, errors.New("session socket needs an owner-only 0700 directory owned by this user")
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("session daemon already running")
	}
	release := func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }
	if st, err = os.Lstat(path); err == nil {
		if st.Mode()&os.ModeSocket == 0 {
			release()
			return nil, fmt.Errorf("refusing to replace non-socket %s", path)
		}
		if c, err := net.Dial("unix", path); err == nil {
			c.Close()
			release()
			return nil, errors.New("session daemon already listening")
		}
		if err = os.Remove(path); err != nil {
			release()
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		release()
		return nil, err
	}
	return release, nil
}

// Commit to replay and live subscribers under the same lock as attachConn.
// This prevents output from being both replayed and delivered a second time.
func (s *Server) publishOutput(wsID string, id int, data []byte, commit func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	commit()
	for c := range s.subs[wsID] {
		c.sub.enqueuePaneData(uint32(id), data)
	}
}

func (s *Server) ClosePanes() {
	s.opMu.Lock()
	var panes []*Pane
	for _, ws := range s.reg.snapshotView() {
		for _, p := range ws.Panes {
			p.Close()
			panes = append(panes, p)
		}
	}
	// readLoop callbacks can acquire opMu; never wait while holding it.
	s.opMu.Unlock()
	for _, p := range panes {
		if p.readDone != nil {
			<-p.readDone
		}
	}
}
