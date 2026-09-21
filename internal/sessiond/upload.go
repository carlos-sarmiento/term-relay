package sessiond

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const maxUploadSize int64 = 20 << 20
const maxUploadStorage int64 = 256 << 20

type pendingUpload struct {
	file          *os.File
	id, workspace string
	pane          int
	size, written int64
}

// Uploads live beside the daemon socket, in its filesystem namespace. Completed
// files survive browser reconnects and are removed on graceful daemon shutdown.
func (c *conn) cancelUpload() {
	if u := c.upload; u != nil {
		_ = u.file.Close()
		_ = os.Remove(u.file.Name())
		c.srv.uploadBytes -= u.size
		c.srv.uploadCount--
		c.upload = nil
	}
}

func (c *conn) handleUpload(m Message) {
	fail := func(message string) { c.cancelUpload(); c.replyError(m.CID, "upload-failed", message) }
	if m.Type == TypeUploadCancel {
		if c.upload != nil && c.upload.id == m.UploadID {
			c.cancelUpload()
		}
		c.reply(&Message{Type: TypeOK, CID: m.CID})
		return
	}
	if _, ok := c.srv.reg.Pane(c.attached, m.PaneID); !ok || c.attached == "" || c.kind != ClientKindInteractive {
		fail("Upload target is unavailable")
		return
	}
	if m.Type == TypeUploadBegin {
		if c.upload != nil {
			fail("Another upload is in progress")
			return
		}
		if m.UploadSize < 0 || m.UploadSize > maxUploadSize || c.srv.uploadBytes+m.UploadSize > maxUploadStorage || c.srv.uploadCount >= 1024 {
			fail("Upload limit exceeded (20 MiB per file, 256 MiB or 1024 files per daemon)")
			return
		}
		if c.srv.uploadDir == "" {
			dir, err := os.MkdirTemp(filepath.Dir(c.srv.socket), "uploads-")
			if err != nil {
				fail("Could not create upload directory")
				return
			}
			c.srv.uploadDir = dir
		}
		// Keep only a short ASCII extension. Browser filenames never become paths
		// or shell syntax; a random basename also prevents overwriting existing files.
		ext := strings.ToLower(filepath.Ext(m.Name))
		if len(ext) > 12 || strings.IndexFunc(ext, func(r rune) bool { return r != '.' && (r < 'a' || r > 'z') && (r < '0' || r > '9') }) >= 0 {
			ext = ""
		}
		f, err := os.CreateTemp(c.srv.uploadDir, "paste-*"+ext)
		if err != nil {
			fail("Could not create upload file")
			return
		}
		c.upload = &pendingUpload{file: f, id: filepath.Base(f.Name()), workspace: c.attached, pane: m.PaneID, size: m.UploadSize}
		c.srv.uploadBytes += m.UploadSize
		c.srv.uploadCount++
		c.reply(&Message{Type: TypeOK, CID: m.CID, UploadID: c.upload.id})
		return
	}
	u := c.upload
	if u == nil || u.id != m.UploadID || u.workspace != c.attached || u.pane != m.PaneID {
		fail("Upload target changed or upload expired")
		return
	}
	switch m.Type {
	case TypeUploadChunk:
		if len(m.UploadData) == 0 || len(m.UploadData) > 24<<10 || u.written+int64(len(m.UploadData)) > u.size {
			fail("Invalid upload chunk")
			return
		}
		n, err := u.file.Write(m.UploadData)
		u.written += int64(n)
		if err != nil {
			fail("Could not write upload")
			return
		}
		c.reply(&Message{Type: TypeOK, CID: m.CID})
	case TypeUploadFinish:
		if u.written != u.size {
			fail("Upload is incomplete")
			return
		}
		if err := u.file.Close(); err != nil {
			fail("Could not finish upload")
			return
		}
		path, err := filepath.Abs(u.file.Name())
		if err != nil {
			fail(fmt.Sprint(err))
			return
		}
		c.upload = nil
		c.reply(&Message{Type: TypeOK, CID: m.CID, UploadPath: path})
	}
}
