package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Retry waits. The first retry comes after retryFirst, and each one after
// that waits twice as long, up to retryMax. A run that really got going
// starts the count again.
const (
	retryFirst = 5 * time.Second
	retryMax   = 60 * time.Second
	// While something stays down, the operator is reminded this often and
	// no more.
	remindEvery = 60 * time.Second
)

func nextBackoff(d time.Duration) time.Duration {
	if d < retryFirst {
		return retryFirst
	}
	if d *= 2; d > retryMax {
		return retryMax
	}
	return d
}

// Encoder feeds the programme to an ffmpeg process, for a stream or a
// recording. A stalled encoder drops audio rather than disturbing the air.
type Encoder struct {
	Name   string
	ArgsFn func() []string // Called for each attempt, so retries can use a new file.
	Retry  bool
	Secret string
	Notify func(string)
	// File says the last argument is a file on disk. An attempt that dies
	// without writing anything then removes its empty file.
	File bool
	// SlowAfter, when set, makes the encoder say it is still not running
	// after that long. Used for the stream, where "not yet" usually means a
	// wrong server or port.
	SlowAfter time.Duration
	// Fallback is asked when an attempt fails and no attempt has worked
	// yet. It reports true if ArgsFn will now give different arguments, in
	// which case the next attempt follows at once.
	Fallback func() bool
	// GaveUp is called when the encoder stops for good by itself.
	GaveUp func()

	running  atomic.Bool
	mix      *Mixer
	sink     *Sink
	stop     chan struct{}
	finished chan struct{}
	once     sync.Once
}

func StartEncoder(m *Mixer, e *Encoder) *Encoder {
	e.mix, e.sink = m, m.AddSink()
	e.stop, e.finished = make(chan struct{}), make(chan struct{})
	go e.run()
	return e
}

// Running reports whether ffmpeg is writing output right now.
func (e *Encoder) Running() bool { return e.running.Load() }

func (e *Encoder) clean(s string) string {
	s = strings.TrimSpace(s)
	if e.Secret != "" {
		s = strings.ReplaceAll(s, e.Secret, "(password)")
	}
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// progressWatch reads ffmpeg's -progress output and calls started once, the
// first time ffmpeg reports that it has written something. For a stream that
// only happens after the server has answered and accepted the connection.
type progressWatch struct {
	buf     []byte
	seen    bool
	started func()
}

func (p *progressWatch) Write(b []byte) (int, error) {
	if p.seen {
		return len(b), nil
	}
	p.buf = append(p.buf, b...)
	for {
		i := bytes.IndexByte(p.buf, '\n')
		if i < 0 {
			break
		}
		line := string(p.buf[:i])
		p.buf = p.buf[i+1:]
		if progressShowsOutput(line) {
			p.seen = true
			p.buf = nil
			p.started()
			break
		}
	}
	if len(p.buf) > 4096 {
		p.buf = nil // Not progress output at all; do not let it grow.
	}
	return len(b), nil
}

// progressShowsOutput reports whether one line of ffmpeg's progress output
// says that output has been written.
func progressShowsOutput(line string) bool {
	k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
	if !ok || (k != "total_size" && k != "out_time_us") {
		return false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	return err == nil && n > 0
}

// What kind of failure an attempt ended with.
type failure int

const (
	failOther failure = iota
	failRefused
	failDiskFull
)

func classifyFailure(msg string) failure {
	m := strings.ToLower(msg)
	switch {
	case strings.Contains(m, "401 unauthorized") || strings.Contains(m, "403 forbidden") ||
		strings.Contains(m, "authorization failed") || strings.Contains(m, "access denied"):
		return failRefused
	case strings.Contains(m, "no space left"):
		return failDiskFull
	}
	return failOther
}

// runOnce runs ffmpeg once. ran says whether it ever wrote output.
func (e *Encoder) runOnce() (stopped, ran bool, msg string) {
	args := e.ArgsFn()
	cmd := exec.Command("ffmpeg", append([]string{"-progress", "pipe:1"}, args...)...)
	cmd.SysProcAttr = childAttr()
	var errs bytes.Buffer
	cmd.Stderr = &errs
	var started atomic.Bool
	cmd.Stdout = &progressWatch{started: func() {
		started.Store(true)
		e.running.Store(true)
		e.Notify(e.Name + " running.")
	}}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return false, false, err.Error()
	}
	if err := cmd.Start(); err != nil {
		return false, false, err.Error()
	}
	exit := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	defer e.running.Store(false)
	go func() { exit <- cmd.Wait() }()
	go pump(e.sink.ch, stdin, done)
	if e.SlowAfter > 0 {
		slow := time.AfterFunc(e.SlowAfter, func() {
			if !started.Load() {
				e.Notify(e.Name + " has not connected after " + fmtDur(e.SlowAfter.Seconds()) +
					". Still trying. You are not on the stream yet. Check the server, port and mount point.")
			}
		})
		defer slow.Stop()
	}
	select {
	case <-e.stop:
		stdin.Close()
		select {
		case <-exit:
		case <-time.After(3 * time.Second):
			cmd.Process.Kill()
			<-exit
		}
		return true, started.Load(), ""
	case <-exit:
		if e.File && !started.Load() && len(args) > 0 {
			removeIfEmpty(args[len(args)-1])
		}
		return false, started.Load(), e.clean(errs.String())
	}
}

// removeIfEmpty deletes a file that an attempt created but never wrote to.
func removeIfEmpty(path string) {
	if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() && st.Size() == 0 {
		os.Remove(path)
	}
}

func pump(ch <-chan []byte, w io.Writer, done <-chan struct{}) {
	for {
		select {
		case b := <-ch:
			if _, err := w.Write(b); err != nil {
				return
			}
		case <-done:
			return
		}
	}
}

func (e *Encoder) giveUp(msg string) {
	e.Notify(msg)
	if e.GaveUp != nil {
		e.GaveUp()
	}
}

func (e *Encoder) run() {
	defer close(e.finished)
	defer e.mix.RemoveSink(e.sink)
	var delay time.Duration
	var told time.Time // When the operator last heard about this outage.
	everRan := false
	for {
		stopped, ran, msg := e.runOnce()
		if stopped {
			return
		}
		if msg == "" {
			msg = "the encoder stopped"
		}
		if ran {
			everRan = true
			delay, told = 0, time.Time{} // It worked for a while: a new outage.
		}
		if !everRan && e.Fallback != nil && e.Fallback() {
			continue
		}
		switch classifyFailure(msg) {
		case failRefused:
			e.giveUp(e.Name + " stopped: the server refused the username or password. " +
				"Correct them in Options, then start it again.")
			return
		case failDiskFull:
			e.giveUp(e.Name + " stopped: the disk is full. Free some space, then start it again.")
			return
		}
		if !e.Retry {
			e.giveUp(e.Name + " failed: " + msg)
			return
		}
		delay = nextBackoff(delay)
		switch {
		case told.IsZero():
			e.Notify(e.Name + " dropped: " + msg + ". Retrying.")
			told = time.Now()
		case time.Since(told) >= remindEvery:
			e.Notify(e.Name + " is still down: " + msg + ". Still retrying.")
			told = time.Now()
		}
		select {
		case <-e.stop:
			return
		case <-time.After(delay):
		}
	}
}

// Stop ends the encoder and waits for it to finish its output.
func (e *Encoder) Stop() {
	e.once.Do(func() { close(e.stop) })
	<-e.finished
}
