package sessiond

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUploadRoundTripAndLimits(t *testing.T) {
	srv, socket, done, cancel := startTestServer(t)
	defer cancel()
	nc := dialMust(t, socket)
	defer nc.Close()
	ws := srv.Registry().List()[0].WorkspaceID
	writeControlMust(t, nc, &Message{Type: TypeAttach, WorkspaceID: ws, ClientKind: ClientKindInteractive})
	readControlUntil(t, nc, TypeComposition)
	writeControlMust(t, nc, &Message{Type: TypeCreatePane, Cmd: []string{"cat"}, Cols: 80, Rows: 24})
	pane := readControlUntil(t, nc, TypePaneCreated).PaneID
	var cid uint64
	call := func(m Message, expected string) Message {
		t.Helper()
		cid++
		m.CID = cid
		m.PaneID = pane
		writeControlMust(t, nc, &m)
		r := readControlUntil(t, nc, expected)
		if r.CID != cid {
			t.Fatalf("wrong CID: %+v", r)
		}
		return *r
	}
	call(Message{Type: TypeUploadBegin, UploadSize: maxUploadSize + 1}, TypeError)
	data := bytes.Repeat([]byte{0, 1, 2, 255}, 10000)
	begin := call(Message{Type: TypeUploadBegin, Name: "../../evil;$(touch nope).PNG", UploadSize: int64(len(data))}, TypeOK)
	for offset := 0; offset < len(data); offset += 24000 {
		end := min(offset+24000, len(data))
		call(Message{Type: TypeUploadChunk, UploadID: begin.UploadID, UploadData: data[offset:end]}, TypeOK)
	}
	result := call(Message{Type: TypeUploadFinish, UploadID: begin.UploadID}, TypeOK)
	got, err := os.ReadFile(result.UploadPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("uploaded bytes mismatch: %v", err)
	}
	if filepath.Ext(result.UploadPath) != ".png" || filepath.Dir(filepath.Dir(result.UploadPath)) != filepath.Dir(socket) {
		t.Fatalf("unsafe upload path %q", result.UploadPath)
	}
	st, _ := os.Stat(result.UploadPath)
	if st.Mode().Perm() != 0600 {
		t.Fatalf("file permissions %v", st.Mode())
	}
	st, _ = os.Stat(filepath.Dir(result.UploadPath))
	if st.Mode().Perm() != 0700 {
		t.Fatalf("directory permissions %v", st.Mode())
	}
	begin = call(Message{Type: TypeUploadBegin, UploadSize: 2}, TypeOK)
	call(Message{Type: TypeUploadChunk, UploadID: begin.UploadID, UploadData: []byte{1, 2, 3}}, TypeError)
	begin = call(Message{Type: TypeUploadBegin, UploadSize: 2}, TypeOK)
	call(Message{Type: TypeUploadFinish, UploadID: begin.UploadID}, TypeError)
	begin = call(Message{Type: TypeUploadBegin, UploadSize: 2}, TypeOK)
	call(Message{Type: TypeUploadCancel, UploadID: begin.UploadID}, TypeOK)
	begin = call(Message{Type: TypeUploadBegin, UploadSize: 2}, TypeOK)
	pendingPath := filepath.Join(filepath.Dir(result.UploadPath), begin.UploadID)
	nc.Close()
	deadline := time.Now().Add(time.Second)
	for {
		_, err = os.Stat(pendingPath)
		if os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("partial upload survived disconnect")
		}
		time.Sleep(time.Millisecond * 5)
	}
	if _, err = os.Stat(result.UploadPath); err != nil {
		t.Fatal("completed upload lost on disconnect", err)
	}
	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(result.UploadPath); !os.IsNotExist(err) {
		t.Fatal("upload survived daemon shutdown")
	}
}
