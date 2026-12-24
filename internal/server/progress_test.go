package server

import (
	"bytes"
	"testing"
	"time"
)

func TestTaskLine(t *testing.T) {
	for _, c := range []struct {
		name       string
		size, done int64
		want       string
	}{
		{"no data yet", 100 << 20, 0, "goide: downloading  10s"},
		{"half", 100 << 20, 50 << 20, "goide: [############------------]  50%  50/100 MB  5.0 MB/s  10s left"},
		{"complete", 100 << 20, 100 << 20, "goide: [########################] 100%  100/100 MB  10.0 MB/s  0s left"},
		{"more than announced", 100 << 20, 200 << 20, "goide: [########################] 100%  200/100 MB  20.0 MB/s  0s left"},
		{"unknown size", 0, 50 << 20, "goide: downloading  50 MB  5.0 MB/s"},
	} {
		task := &task{label: "downloading", size: c.size}
		task.done.Store(c.done)
		if got := task.line(10 * time.Second); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

func TestTaskPrintsPlainLinesWithoutTerminal(t *testing.T) {
	var out bytes.Buffer
	task := startTask(&out, "downloading", 4<<20)
	for range 8 {
		_, _ = task.Write(make([]byte, 1<<19))
	}
	task.stop()
	want := "goide: downloading, 4 MB\ngoide: 25%\ngoide: 50%\ngoide: 75%\ngoide: 100%\n"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}
