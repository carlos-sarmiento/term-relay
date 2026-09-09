package sessiond

import (
	"reflect"
	"strings"
	"testing"
)

func TestScanOSC133(t *testing.T) {
	bel := "\x07"
	esc := "\x1b"
	st := "\x1b\\"

	tests := []struct {
		name     string
		data     string
		wantCode int
		wantOK   bool
	}{
		{
			name:     "BEL terminator no exit code",
			data:     esc + "]133;D" + bel,
			wantCode: 0,
			wantOK:   true,
		},
		{
			name:     "ST terminator no exit code",
			data:     esc + "]133;D" + st,
			wantCode: 0,
			wantOK:   true,
		},
		{
			name:     "BEL exit code 0",
			data:     esc + "]133;D;0" + bel,
			wantCode: 0,
			wantOK:   true,
		},
		{
			name:     "BEL exit code 1",
			data:     esc + "]133;D;1" + bel,
			wantCode: 1,
			wantOK:   true,
		},
		{
			name:     "BEL exit code 127",
			data:     esc + "]133;D;127" + bel,
			wantCode: 127,
			wantOK:   true,
		},
		{
			name:     "ST exit code 2",
			data:     esc + "]133;D;2" + st,
			wantCode: 2,
			wantOK:   true,
		},
		{
			name:     "mid-buffer sequence with surrounding output",
			data:     "output\r\n" + esc + "]133;D;1" + bel + "next",
			wantCode: 1,
			wantOK:   true,
		},
		{
			name:     "no OSC 133",
			data:     "just some terminal output\r\n",
			wantCode: 0,
			wantOK:   false,
		},
		{
			name:     "other marker A",
			data:     esc + "]133;A" + bel,
			wantCode: 0,
			wantOK:   false,
		},
		{
			name:     "partial sequence at end no terminator",
			data:     esc + "]133;D;1",
			wantCode: 0,
			wantOK:   false,
		},
		{
			name:     "empty input",
			data:     "",
			wantCode: 0,
			wantOK:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, ok := scanOSC133([]byte(tt.data))
			if ok != tt.wantOK {
				t.Errorf("scanOSC133(%q) found=%v, want %v", tt.data, ok, tt.wantOK)
			}
			if code != tt.wantCode {
				t.Errorf("scanOSC133(%q) code=%d, want %d", tt.data, code, tt.wantCode)
			}
		})
	}
}

func TestOSC133Streaming(t *testing.T) {
	input := "text\x1b]133;D;1\x07\x1b]133;D\x1b\\" +
		"\x1b]133;D;bad\x07\x1b]133;Done\x07\x1b]133;D;\x07" +
		"\x1b]133;D;" + strings.Repeat("9", 10000) + "\x07" +
		"\x1b]unterminated\x1b]133;D;2\x1b\\\x1b]133;D;3\x07"
	// Every two-chunk split includes splits in the prefix, payload and ST.
	for split := 0; split <= len(input); split++ {
		var p osc133Parser
		var got []int
		emit := func(code int) { got = append(got, code) }
		p.feed([]byte(input[:split]), emit)
		p.feed([]byte(input[split:]), emit)
		if !reflect.DeepEqual(got, []int{1, 0, 2, 3}) {
			t.Fatalf("split %d: %v", split, got)
		}
		if p.n > len(p.payload) {
			t.Fatal("unbounded payload")
		}
	}
	var p osc133Parser
	var got []int
	for i := range input {
		p.feed([]byte{input[i]}, func(code int) { got = append(got, code) })
	}
	if !reflect.DeepEqual(got, []int{1, 0, 2, 3}) {
		t.Fatal(got)
	}
}

func TestOSC133CallbackAfterCommit(t *testing.T) {
	committed := make(chan struct{})
	observed := make(chan int, 2)
	p, err := NewPane(1, []string{"/bin/sh", "-c", "printf '\\033]133;D;2\\007\\033]133;D;3\\007'"}, 80, 24,
		nil, nil, nil, func(_ int, m *Message) {
			select {
			case <-committed:
			default:
				t.Error("prompt before output commit")
			}
			observed <- m.ExitCode
		}, "", func(data []byte, commit func()) {
			commit()
			select {
			case <-committed:
			default:
				close(committed)
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	<-p.readDone
	close(observed)
	var got []int
	for code := range observed {
		got = append(got, code)
	}
	if !reflect.DeepEqual(got, []int{2, 3}) {
		t.Fatal(got)
	}
}
