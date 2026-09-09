package sessiond

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/vt"
)

// Read the synchronous input pipe while generating input (or query replies).
func replayInput(t *testing.T, e *vt.Emulator, action func()) string {
	t.Helper()
	const end = "\x00replay-test-input-end\x00"
	result := make(chan []byte, 1)
	go func() {
		var output []byte
		chunk := make([]byte, 1024)
		for {
			n, err := e.Read(chunk)
			output = append(output, chunk[:n]...)
			if bytes.HasSuffix(output, []byte(end)) {
				result <- output[:len(output)-len(end)]
				return
			}
			if err != nil {
				result <- output
				return
			}
		}
	}()
	action()
	// Emulator.Close mutates its reader pointer. Stop reading through a private
	// sentinel and join the reader before closing, just like production does.
	e.SendText(end)
	output := <-result
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	return string(output)
}

func TestVTReplayInputModes(t *testing.T) {
	const enabled = "\x1b[?1;2004h\x1b="
	for _, tc := range []struct {
		name, stream string
		on           bool
	}{
		{"defaults", "", false},
		{"enabled", enabled, true},
		{"disabled", enabled + "\x1b[?2004;1l\x1b>", false},
		{"keypad-dec-mode", "\x1b[?66;2004;1h", true},
		{"reset", enabled + "\x1bc", false},
		{"soft-reset", enabled + "\x1b[!p", false},
		{"soft-reset-and-enable", enabled + "\x1b[!p" + enabled, true},
		{"reset-and-enable", enabled + "\x1bc" + enabled, true},
		{"alternate-screen", enabled + "hello\x1b[?1049hTUI", true},
		{"reset-in-alternate", enabled + "hello\x1b[?1049hTUI\x1bc", false},
		{"soft-reset-in-alternate", enabled + "hello\x1b[?1049hTUI\x1b[!p", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for split := 0; split <= len(tc.stream); split++ {
				b := NewVTBuffer(20, 10)
				b.Write([]byte(tc.stream[:split]))
				b.Write([]byte(tc.stream[split:]))
				e := vt.NewEmulator(20, 10)
				e.Write(b.Replay())
				got := replayInput(t, e, func() {
					e.SendKey(vt.KeyPressEvent{Code: vt.KeyUp})
					e.Paste("one\ntwo")
					e.SendKey(vt.KeyPressEvent{Code: vt.KeyKp1})
				})
				want := "\x1b[Aone\ntwo1"
				if tc.on {
					want = "\x1bOA\x1b[200~one\ntwo\x1b[201~\x1bOq"
				}
				if got != want {
					t.Fatalf("split %d: generated input %q, want %q", split, got, want)
				}
				b.emu.Close()
			}
		})
	}
}

func TestVTReplayStreamSplits(t *testing.T) {
	for _, stream := range []string{
		"\x1b[?1000;1006h",
		"\x1b[?1006;1000h\x1b[?1000;1006l",
		"\x1b[?1002;1006h\x1b[?1000l",
		"\x1b[?1003;1006h\x1bc",
		"\x1b[?1;2004;1000;1006hhello\x1b[!p",
		"hé界\x1b[?1049;1;2004hTUI",
		"hello\x1b[?1049hfirst\x1b[?1049hsecond",
		"hello\x1b[?1049hfirst\x1b[?1049lMAIN\x1b[?1049hsecond",
		"hello\x1b[?1047;1049hTUI",
		"\x1b[2;3H\x1b7\x1b[8;9H",
		"\x1b[2;3H\x1b[s\x1b[8;9H",
		"\x1b[2;3H\x1b[?1048h\x1b[8;9H",
	} {
		t.Run(fmt.Sprintf("%q", stream), func(t *testing.T) {
			whole := NewVTBuffer(20, 10)
			defer whole.emu.Close()
			whole.Write([]byte(stream))
			want := whole.Replay()
			for split := 0; split <= len(stream); split++ {
				b := NewVTBuffer(20, 10)
				b.Write([]byte(stream[:split]))
				b.Write([]byte(stream[split:]))
				if got := b.Replay(); !bytes.Equal(got, want) {
					t.Fatalf("split %d:\ngot  %q\nwant %q", split, got, want)
				}
				b.emu.Close()
			}
			oneByte := NewVTBuffer(20, 10)
			defer oneByte.emu.Close()
			for i := range len(stream) {
				oneByte.Write([]byte(stream[i : i+1]))
			}
			if got := oneByte.Replay(); !bytes.Equal(got, want) {
				t.Fatalf("byte-at-a-time:\ngot  %q\nwant %q", got, want)
			}
		})
	}
}

func TestVTReplayGroupedMouseModes(t *testing.T) {
	for _, mode := range []int{1000, 1002, 1003} {
		for _, reverse := range []bool{false, true} {
			b := NewVTBuffer(20, 10)
			group := fmt.Sprintf("%d;1006", mode)
			if reverse {
				group = fmt.Sprintf("1006;%d", mode)
			}
			b.Write([]byte("\x1b[?" + group + "h"))
			for _, want := range []string{fmt.Sprintf("\x1b[?%dh", mode), "\x1b[?1006h"} {
				if !bytes.Contains(b.Replay(), []byte(want)) {
					t.Fatalf("group %s missing %q", group, want)
				}
			}
			b.Write([]byte("\x1b[?" + group + "l"))
			if b.mouseTrackingMode != 0 || b.mouseSGR {
				t.Fatalf("group %s did not reset mouse modes", group)
			}
			b.emu.Close()
		}
	}
}

func TestVTReplayCoalescedMainScreen(t *testing.T) {
	for _, stream := range []string{
		"hello\x1b[?1049hTUI",
		"hello\x1b[?1049hTUI\x1b[?1049hMORE",
		"hello\x1b[?1049hTUI\x1b[?1049l world\x1b[?1049hMORE",
	} {
		b := NewVTBuffer(20, 10)
		b.Write([]byte(stream))
		e := vt.NewEmulator(20, 10)
		e.Write(b.Replay())
		b.Write([]byte("\x1b[?1049l"))
		e.Write([]byte("\x1b[?1049l"))
		if e.String() != b.emu.Emulator.String() || !strings.Contains(e.String(), "hello") {
			t.Errorf("stream %q restored main %q, want %q", stream, e.String(), b.ScreenText())
		}
		if e.CursorPosition() != b.emu.Emulator.CursorPosition() {
			t.Errorf("main cursor got %v, want %v", e.CursorPosition(), b.emu.Emulator.CursorPosition())
		}
		e.Close()
		b.emu.Close()
	}
}

func TestVTReplaySavedCursorBoundary(t *testing.T) {
	for _, prefix := range []string{"", "main\x1b[?1049h"} {
		for _, save := range []string{"\x1b7", "\x1b[s", "\x1b[?1048h", "\x1b[?1049h"} {
			if save == "\x1b[?1049h" && prefix == "" {
				continue // First entry saves the main register, not the alternate one.
			}
			b := NewVTBuffer(20, 10)
			b.Write([]byte(prefix + "\x1b[2;3H" + save + "\x1b[8;9H"))
			e := vt.NewEmulator(20, 10)
			e.Write(b.Replay())
			e.Write([]byte("\x1b8X"))
			if cell := e.CellAt(2, 1); cell == nil || cell.Content != "X" {
				t.Errorf("prefix %q save %q: restore did not write at row 2, col 3", prefix, save)
			}
			e.Close()
			b.emu.Close()
		}
	}
}

func TestVTReplayQueryReplies(t *testing.T) {
	b := NewVTBuffer(20, 10)
	got := replayInput(t, b.emu.Emulator, func() {
		b.Write([]byte("\x1b[2;3H\x1b7\x1b[6nhello\x1b[?1049h\x1b[6n"))
	})
	if want := "\x1b[2;3R\x1b[1;1R"; got != want {
		t.Fatalf("query replies %q, want %q", got, want)
	}
}

func TestVTReplaySoftReset(t *testing.T) {
	for _, prefix := range []string{"", "main\x1b[?1049h"} {
		b := NewVTBuffer(20, 10)
		b.Write([]byte(prefix + "hello\x1b[2;3H\x1b7\x1b[?1;66;2004;1000;1006h\x1b[!p"))
		e := vt.NewEmulator(20, 10)
		e.Write(b.Replay())
		if !strings.Contains(e.String(), "hello") || e.IsAltScreen() != (prefix != "") {
			t.Errorf("soft reset changed visible screen: %q", e.String())
		}
		if !b.mouseSGR || b.mouseTrackingMode != 1000 {
			t.Error("soft reset cleared mouse modes")
		}
		e.Write([]byte("\x1b8X"))
		if cell := e.CellAt(0, 0); cell == nil || cell.Content != "X" {
			t.Error("soft reset did not reset replay's saved cursor to home")
		}
		e.Close()
		b.emu.Close()
	}
}

func TestVTReplayMainSavedRegister(t *testing.T) {
	for _, stream := range []string{
		"\x1b[2;3H\x1b7\x1b[4;5H\x1b[?1047hTUI",
		"\x1b[4;5H\x1b7\x1b[2;3H\x1b[?1048;1047hTUI",
	} {
		b := NewVTBuffer(20, 10)
		b.Write([]byte(stream))
		e := vt.NewEmulator(20, 10)
		e.Write(b.Replay())
		e.Write([]byte("\x1b[?1047l\x1b8X"))
		if cell := e.CellAt(2, 1); cell == nil || cell.Content != "X" {
			t.Errorf("stream %q: alternate-screen replay overwrote the main saved register", stream)
		}
		e.Close()
		b.emu.Close()
	}
}

func TestVTReplayResetHistoryAccounting(t *testing.T) {
	stream := "one\r\ntwo\r\nthree\r\nfour\r\n\x1bcfive\r\nsix\r\nseven\r\n"
	whole := NewVTBuffer(20, 2)
	defer whole.emu.Close()
	whole.Write([]byte(stream))
	want, start, _ := whole.ScrollbackPage(nil, 100)
	for split := 0; split <= len(stream); split++ {
		b := NewVTBuffer(20, 2)
		b.Write([]byte(stream[:split]))
		b.Write([]byte(stream[split:]))
		got, gotStart, _ := b.ScrollbackPage(nil, 100)
		if fmt.Sprint(got) != fmt.Sprint(want) || gotStart != start {
			t.Errorf("split %d: history %q at %d, want %q at %d", split, got, gotStart, want, start)
		}
		if len(got) != 5 {
			t.Errorf("split %d: got %d scrolled lines, want 5: %q", split, len(got), got)
		}
		b.emu.Close()
	}
}
