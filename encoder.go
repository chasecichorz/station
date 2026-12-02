package main

import (
	"bytes"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Encoder feeds the programme to an ffmpeg process, for a stream or a
// recording. A stalled encoder drops audio rather than disturbing the air.
type Encoder struct {
	Name     string
	ArgsFn   func() []string // Called for each attempt, so retries can use a new file.
	Retry    bool
	Secret   string
	Notify   func(string)
	mix      *Mixer
	sink     *Sink
	stop     chan struct{}
	finished chan struct{}
	once     sync.Once
}

func StartEncoder(m *Mixer, name string, args func() []string, retry bool, secret string, notify func(string)) *Encoder {
	e := &Encoder{Name: name, ArgsFn: args, Retry: retry, Secret: secret, Notify: notify,
		mix: m, sink: m.AddSink(), stop: make(chan struct{}), finished: make(chan struct{})}
	go e.run()
	return e
}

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

func (e *Encoder) runOnce() (stopped bool, msg string) {
	cmd := exec.Command("ffmpeg", e.ArgsFn()...)
	cmd.SysProcAttr = childAttr()
	var errs bytes.Buffer
	cmd.Stderr = &errs
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return false, err.Error()
	}
	if err := cmd.Start(); err != nil {
		return false, err.Error()
	}
	exit := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	go func() { exit <- cmd.Wait() }()
	go pump(e.sink.ch, stdin, done)
	ok := time.AfterFunc(3*time.Second, func() { e.Notify(e.Name + " running.") })
	defer ok.Stop()
	select {
	case <-e.stop:
		stdin.Close()
		select {
		case <-exit:
		case <-time.After(3 * time.Second):
			cmd.Process.Kill()
			<-exit
		}
		return true, ""
	case <-exit:
		return false, e.clean(errs.String())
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

func (e *Encoder) run() {
	defer close(e.finished)
	defer e.mix.RemoveSink(e.sink)
	for {
		stopped, msg := e.runOnce()
		if stopped {
			return
		}
		if msg == "" {
			msg = "the encoder stopped"
		}
		if !e.Retry {
			e.Notify(e.Name + " failed: " + msg)
			return
		}
		e.Notify(e.Name + " dropped: " + msg + ". Retrying in 5 seconds.")
		select {
		case <-e.stop:
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// Stop ends the encoder and waits for it to finish its output.
func (e *Encoder) Stop() {
	e.once.Do(func() { close(e.stop) })
	<-e.finished
}
