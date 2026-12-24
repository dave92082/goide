package server

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	barWidth  = 24
	clearLine = "\r\x1b[K"
)

// task reports one long step. On a terminal it redraws a single line; in a
// log or for an agent it prints plain lines.
type task struct {
	out     io.Writer
	label   string
	size    int64 // 0 when unknown
	done    atomic.Int64
	quarter int64
	live    bool
	start   time.Time
	quit    chan struct{}
	drawn   sync.WaitGroup
}

func startTask(out io.Writer, label string, size int64) *task {
	t := &task{out: out, label: label, size: max(size, 0), live: isTerminal(out), start: time.Now(), quit: make(chan struct{})}
	if !t.live {
		if t.size > 0 {
			label += ", " + megabytes(t.size)
		}
		fmt.Fprintf(out, "goide: %s\n", label)
		return t
	}
	t.drawn.Add(1)
	go func() {
		defer t.drawn.Done()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			fmt.Fprint(out, clearLine+t.line(time.Since(t.start)))
			select {
			case <-tick.C:
			case <-t.quit:
				fmt.Fprint(out, clearLine)
				return
			}
		}
	}()
	return t
}

// stop ends the live line, so that the next message starts on a clean one. It
// returns the duration of the task.
func (t *task) stop() time.Duration {
	close(t.quit)
	t.drawn.Wait()
	return time.Since(t.start).Round(time.Second)
}

// Write counts the bytes of a download.
func (t *task) Write(b []byte) (int, error) {
	done := t.done.Add(int64(len(b)))
	if !t.live && t.size > 0 && done*4/t.size > t.quarter {
		t.quarter = done * 4 / t.size
		fmt.Fprintf(t.out, "goide: %d%%\n", t.quarter*25)
	}
	return len(b), nil
}

func (t *task) line(elapsed time.Duration) string {
	done := t.done.Load()
	if done == 0 {
		return fmt.Sprintf("goide: %s  %s", t.label, elapsed.Round(time.Second))
	}
	rate := float64(done) / max(elapsed.Seconds(), 0.001)
	speed := fmt.Sprintf("%.1f MB/s", rate/(1<<20))
	if t.size == 0 {
		return fmt.Sprintf("goide: %s  %s  %s", t.label, megabytes(done), speed)
	}
	filled := int(min(done, t.size) * barWidth / t.size)
	left := time.Duration(float64(max(t.size-done, 0)) / rate * float64(time.Second)).Round(time.Second)
	return fmt.Sprintf("goide: [%s%s] %3d%%  %d/%s  %s  %s left",
		strings.Repeat("#", filled), strings.Repeat("-", barWidth-filled),
		min(done, t.size)*100/t.size, done>>20, megabytes(t.size), speed, left)
}

func megabytes(n int64) string { return fmt.Sprintf("%d MB", n>>20) }

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || os.Getenv("TERM") == "dumb" {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
