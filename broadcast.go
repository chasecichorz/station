package main

import (
	"encoding/base64"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

func (a *App) notifyPost(s string) {
	a.post <- func() {
		if s == "Stream running." {
			a.say("%s", s)
			a.resendTitle()
		} else if !strings.HasSuffix(s, "running.") {
			a.alert("%s", s)
		}
	}
}

func (a *App) toggleStream() {
	if a.stream != nil {
		e := a.stream
		a.stream = nil
		a.say("Stopping the stream.")
		go func() {
			e.Stop()
			a.post <- func() {
				if a.stream == nil {
					os.Remove(a.streamHeadersPath())
				}
				a.say("Stream stopped.")
			}
		}()
		if a.recAuto {
			a.recAuto = false
			a.stopRecording()
		}
		return
	}
	if a.cfg.Str("stream_password") == "" {
		a.say("No stream password is set. Press o and fill in the stream settings first.")
		return
	}
	// Everything the encoder needs is worked out here, because it runs
	// beside the main loop and must not read the settings itself.
	headersPath, withLogin, plain, ice := a.streamHeadersPath(), a.streamURL(true), a.streamURL(false), a.iceHeaders()
	headers := streamHeaders(a.cfg.Str("stream_user"), a.cfg.Str("stream_password"), ice)
	a.streamAuthInURL.Store(false)
	// Plain HTTP PUT, because ffmpeg's icecast mode refuses the single-slash
	// mount point that AzuraCast uses by default. Liquidsoap and Icecast both
	// accept this exact request.
	args := pcmInputArgs()
	br := a.cfg.Str("stream_bitrate") + "k"
	ctype := "audio/mpeg"
	if a.cfg.Str("stream_format") == "opus" {
		ctype = "application/ogg"
		args = append(args, "-c:a", "libopus", "-b:a", br, "-f", "ogg")
	} else {
		args = append(args, "-c:a", "libmp3lame", "-b:a", br, "-id3v2_version", "0", "-write_xing", "0", "-f", "mp3")
	}
	args = append(args, "-method", "PUT", "-auth_type", "basic", "-chunked_post", "0", "-send_expect_100", "1",
		"-content_type", ctype)
	e := &Encoder{Name: "Stream", Retry: true, Secret: a.cfg.Str("stream_password"), Notify: a.notifyPost,
		SlowAfter: 20 * time.Second}
	// The password normally travels in a private file that ffmpeg reads, so
	// it is not on ffmpeg's command line where other programs on this
	// computer could see it. streamAuthInURL is the older way, kept as a
	// fallback.
	e.ArgsFn = func() []string {
		// Written fresh for each attempt. If it cannot be written, the
		// password has to go the older way.
		if !a.streamAuthInURL.Load() && writeAtomicMode(headersPath, []byte(headers), 0o600) != nil {
			a.streamAuthInURL.Store(true)
		}
		if a.streamAuthInURL.Load() {
			return append(slices.Clone(args), "-headers", ice, withLogin)
		}
		return append(slices.Clone(args), "-/headers", headersPath, plain)
	}
	// Sending the login from the file is new. If the very first attempt
	// fails for any reason, the next one goes the older, proven way at once,
	// so a server that does not take to the new way still gets on the air.
	e.Fallback = func() bool { return a.streamAuthInURL.CompareAndSwap(false, true) }
	e.GaveUp = func() {
		a.post <- func() {
			if a.stream == e {
				a.stream = nil
				os.Remove(a.streamHeadersPath())
			}
		}
	}
	a.streamDropped, a.streamLossy = 0, false
	a.stream = StartEncoder(a.mix, e)
	a.say("Connecting the stream. You are not on the stream until you hear Stream running.")
	if a.cfg.Bool("rec_auto") && len(a.recorders) == 0 && a.startRecording() {
		a.recAuto = true
	}
}

func (a *App) streamScheme() string {
	return onOff(a.cfg.Bool("stream_https"), "https", "http")
}

func (a *App) iceHeaders() string {
	return "Ice-Name: " + headerSafe(a.cfg.Str("stream_name")) + "\r\nIce-Public: 0\r\n"
}

// headerSafe keeps a setting from breaking out of its header line.
func headerSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}
		return r
	}, s)
}

func (a *App) streamHeadersPath() string { return filepath.Join(a.dir, "stream-headers.private") }

// streamHeaders is what ffmpeg sends with the stream request, login included.
func streamHeaders(user, password, ice string) string {
	login := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	return "Authorization: Basic " + login + "\r\n" + ice
}

// writeStreamHeaders puts the stream login in a file only the owner can read.
func (a *App) writeStreamHeaders() error {
	h := streamHeaders(a.cfg.Str("stream_user"), a.cfg.Str("stream_password"), a.iceHeaders())
	return writeAtomicMode(a.streamHeadersPath(), []byte(h), 0o600)
}

func (a *App) sendTrackTitle(t *Track) {
	a.sendTitle(t.Artist, t.Title, t.Name())
}

func (a *App) sendIdleTitle() {
	a.sendTitle("", "", a.cfg.Str("stream_idle_title"))
}

// resendTitle runs once the server has accepted the stream, because it
// refuses title updates for a stream that is not yet connected.
func (a *App) resendTitle() {
	if a.current != nil {
		a.sendTrackTitle(a.current.Item.Track)
	} else {
		a.sendIdleTitle()
	}
}

// sendTitle tells the server what is playing. Plain Icecast reads song, while
// Liquidsoap, which AzuraCast uses, prefers artist and title. Only the newest
// title is ever retried, and a failure here cannot affect the broadcast.
func (a *App) sendTitle(artist, title, song string) {
	if a.stream == nil || a.cfg.Str("stream_format") != "mp3" {
		return
	}
	q := url.Values{"mount": {a.cfg.Str("stream_mount")}, "mode": {"updinfo"}, "charset": {"UTF-8"}, "song": {song}}
	if artist != "" {
		q.Set("artist", artist)
	}
	if title != "" {
		q.Set("title", title)
	}
	u := a.streamScheme() + "://" + a.cfg.Str("stream_host") + ":" + a.cfg.Str("stream_port") + "/admin/metadata?" + q.Encode()
	user, pass := a.cfg.Str("stream_user"), a.cfg.Str("stream_password")
	seq := a.titleSeq.Add(1)
	go func() {
		problem := ""
		for try := 0; try < 4; try++ {
			if try > 0 {
				time.Sleep(3 * time.Second)
			}
			if a.titleSeq.Load() != seq {
				return
			}
			req, err := http.NewRequest("GET", u, nil)
			if err != nil {
				return
			}
			req.SetBasicAuth(user, pass)
			c := http.Client{Timeout: 5 * time.Second}
			resp, err := c.Do(req)
			if err != nil {
				problem = "the server did not answer"
				continue
			}
			resp.Body.Close()
			if resp.StatusCode/100 == 2 {
				problem = ""
				break
			}
			problem = "the server said " + resp.Status
			if resp.StatusCode == 401 || resp.StatusCode == 403 {
				problem = "the server refused the username or password"
				break
			}
		}
		a.post <- func() {
			if problem != "" && !a.titleFailed {
				a.alert("Song title not sent: %s.", problem)
			}
			a.titleFailed = problem != ""
		}
	}()
}

type recFormat struct {
	Key, Label, Ext string
	Args            []string
}

// Every format is written so the file stays playable if the power fails or
// the program is killed: packets go straight out, and AAC uses a plain stream
// rather than a container that is only finished at the end.
var recFormats = []recFormat{
	{"flac", "FLAC, lossless", ".flac", []string{"-c:a", "flac"}},
	{"wav", "WAV, lossless, very large", ".wav", []string{"-c:a", "pcm_s16le", "-rf64", "auto"}},
	{"mp3", "MP3, 320 kilobits", ".mp3", []string{"-c:a", "libmp3lame", "-b:a", "320k"}},
	{"opus", "Opus, 192 kilobits", ".opus", []string{"-c:a", "libopus", "-b:a", "192k"}},
	{"ogg", "Ogg Vorbis, high quality", ".ogg", []string{"-c:a", "libvorbis", "-q:a", "7"}},
	{"aac", "AAC, 256 kilobits", ".aac", []string{"-c:a", "aac", "-b:a", "256k", "-f", "adts"}},
}

func (a *App) recEnabled(key string) bool {
	return slices.Contains(strings.Split(a.cfg.Str("rec_formats"), ","), key)
}

func (a *App) setRecEnabled(key string, on bool) {
	var keep []string
	for _, f := range recFormats {
		if (f.Key == key && on) || (f.Key != key && a.recEnabled(f.Key)) {
			keep = append(keep, f.Key)
		}
	}
	a.cfg.Set("rec_formats", strings.Join(keep, ","))
	a.saveCfg()
}

func (a *App) toggleRecord() {
	if len(a.recorders) > 0 {
		a.recAuto = false
		a.stopRecording()
		return
	}
	a.startRecording()
}

// startRecording starts one file per chosen format, all sharing a name. If an
// encoder dies mid-show it restarts on a new file, so the show carries on
// being preserved. A full disk stops it instead, since trying again cannot
// help and would only leave a trail of empty files.
func (a *App) startRecording() bool {
	dir := expandHome(a.cfg.Str("record_dir"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		a.alert("Could not create the recording folder: %v.", err)
		return false
	}
	var names []string
	for _, f := range recFormats {
		if !a.recEnabled(f.Key) {
			continue
		}
		args := func() []string {
			path := filepath.Join(dir, time.Now().Format("2006-01-02 15-04-05")+f.Ext)
			out := append(pcmInputArgs(), "-flush_packets", "1")
			out = append(out, f.Args...)
			return append(out, path)
		}
		name := strings.ToUpper(f.Key)
		a.recorders = append(a.recorders, a.startRecorder(name+" recording", args))
		names = append(names, name)
	}
	if len(names) == 0 {
		a.alert("No recording format is chosen. Turn one on in the Recording tab.")
		return false
	}
	a.recDropped = 0
	a.say("Recording %s to %s.", strings.Join(names, " and "), dir)
	return true
}

func (a *App) startRecorder(name string, args func() []string) *Encoder {
	e := &Encoder{Name: name, ArgsFn: args, Retry: true, Notify: a.notifyPost, File: true}
	e.GaveUp = func() {
		a.post <- func() {
			a.recorders = slices.DeleteFunc(a.recorders, func(r *Encoder) bool { return r == e })
			if len(a.recorders) == 0 {
				a.recAuto = false
			}
		}
	}
	return StartEncoder(a.mix, e)
}

func (a *App) stopRecording() {
	recs := a.recorders
	a.recorders = nil
	if len(recs) == 0 {
		return
	}
	a.say("Stopping the recording.")
	go func() {
		var wg sync.WaitGroup
		for _, r := range recs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r.Stop()
			}()
		}
		wg.Wait()
		a.post <- func() { a.say("Recording saved.") }
	}()
}

// checkStream warns, once for each outage, when the stream is connected but
// not taking the programme: the network has stalled and listeners are
// missing audio.
func (a *App) checkStream(now time.Time) {
	if a.stream == nil {
		return
	}
	total := a.stream.sink.Dropped.Load()
	losing := total > a.streamDropped
	a.streamDropped = total
	if !a.stream.Running() {
		// Not connected: the encoder itself reports that.
		a.streamLossy = false
		return
	}
	switch {
	case losing && !a.streamLossy:
		a.streamLossy = true
		a.streamLossAt = now
		a.alert("The stream is losing audio. The network may have stalled. Listeners are missing sound.")
	case losing:
		a.streamLossAt = now
	case a.streamLossy && now.Sub(a.streamLossAt) >= 10*time.Second:
		a.streamLossy = false
		a.say("The stream is carrying audio again.")
	}
}

// checkRecorders warns if the disk has fallen behind and audio was lost.
func (a *App) checkRecorders(now time.Time) {
	var total int64
	for _, r := range a.recorders {
		total += r.sink.Dropped.Load()
	}
	if total > a.recDropped && now.Sub(a.recWarned) >= 30*time.Second {
		a.recWarned = now
		a.alert("The recording is losing audio. The disk may be too slow or full.")
	}
	a.recDropped = total
}

func (a *App) recRow(i int) string {
	switch i {
	case 0:
		return "Recording: " + onOff(len(a.recorders) > 0, "on", "off") + ". Enter or r starts or stops it."
	case 1:
		return "Record whenever the stream is on: " + onOff(a.cfg.Bool("rec_auto"), "on", "off") + "."
	}
	f := recFormats[i-2]
	return f.Label + ": " + onOff(a.recEnabled(f.Key), "on", "off") + "."
}

func (a *App) recKey(k string) bool {
	if k != "enter" {
		return false
	}
	row := a.recView.Cursor
	switch row {
	case 0:
		a.toggleRecord()
		return true
	case 1:
		a.cfg.Set("rec_auto", onOff(!a.cfg.Bool("rec_auto"), "true", "false"))
		a.saveCfg()
	default:
		f := recFormats[row-2]
		a.setRecEnabled(f.Key, !a.recEnabled(f.Key))
	}
	msg := a.recRow(row)
	if row >= 2 && len(a.recorders) > 0 {
		msg += " This applies to the next recording."
	}
	a.say("%s", msg)
	return true
}
