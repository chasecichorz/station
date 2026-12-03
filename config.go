package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Kind int

const (
	KText Kind = iota
	KNumber
	KBool
	KSink
	KSource
	KSecret
	KChoice
)

var settingChoices = map[string][]string{
	"speak_messages": {"all", "alerts", "off"},
	"stream_format":  {"mp3", "opus"},
}

type Setting struct {
	Key, Label, Help, Default string
	Kind                      Kind
}

func settingsSchema() []Setting {
	home, _ := os.UserHomeDir()
	return []Setting{
		{"library_dirs", "Music folders", "Folders to scan, separated by semicolons.", filepath.Join(home, "Music"), KText},
		{"air_device", "Air output", "Where the programme plays locally.", "default", KSink},
		{"cue_device", "Cue output", "Where pre-listen and alarm beeps play. Never sent to listeners.", "default", KSink},
		{"mic_device", "Microphone", "The microphone input.", "default", KSource},
		{"crossfade", "Crossfade seconds", "Overlap between tracks in automation when a track has no segue mark.", "2", KNumber},
		{"stop_fade", "Stop fade seconds", "Length of the fade when you stop or skip.", "1.5", KNumber},
		{"mic_duck", "Music level under microphone, percent", "How loud the music stays while the microphone is open.", "25", KNumber},
		{"monitor_mic", "Hear microphone on air output", "Leave off when using speakers, or you will get feedback.", "false", KBool},
		{"end_alarm", "End of track alarm seconds", "Warns before a track ends, when live. Zero turns it off.", "10", KNumber},
		{"intro_alarm", "Intro alarm seconds", "Warns before an intro mark. Zero turns it off.", "5", KNumber},
		{"mic_alarm", "Microphone alarm seconds", "Reminds you the microphone is open. Zero turns it off.", "120", KNumber},
		{"dead_air", "Dead air alarm seconds", "Warns when nothing is on the air. Zero turns it off.", "5", KNumber},
		{"speak_messages", "Speak messages through speech dispatcher", "All, alerts only, or off. Enter changes it.", "all", KChoice},
		{"tt_link", "TeamTalk link", "", "false", KBool},
		{"tt_on_air", "Callers on the air", "", "true", KBool},
		{"tt_send", "Send to TeamTalk", "", "true", KBool},
		{"tt_recv_level", "Caller level", "", "100", KNumber},
		{"tt_send_level", "Send level", "", "100", KNumber},
		{"tt_duck", "Music dips for callers", "", "true", KBool},
		{"tt_monitor", "Hear callers on air output", "", "true", KBool},
		{"stream_host", "Stream server", "Icecast or AzuraCast server name or address.", "localhost", KText},
		{"stream_port", "Stream port", "For AzuraCast, the DJ port shown on its Streamers page.", "8000", KNumber},
		{"stream_mount", "Stream mount point", "For AzuraCast, the DJ mount point shown on its Streamers page, usually a single slash.", "/stream", KText},
		{"stream_user", "Stream user", "For AzuraCast, your streamer username.", "source", KText},
		{"stream_password", "Stream password", "For AzuraCast, your streamer password.", "", KSecret},
		{"stream_https", "Encrypted stream connection", "Sends the stream and its password over HTTPS. Only turn on if your server offers HTTPS on the stream port.", "false", KBool},
		{"stream_format", "Stream format", "Mp3 or opus. Enter changes it. Song titles only reach listeners with mp3.", "mp3", KChoice},
		{"stream_bitrate", "Stream bitrate", "Kilobits per second.", "128", KNumber},
		{"stream_name", "Station name", "Sent to listeners' players.", "Station", KText},
		{"stream_idle_title", "Title between songs", "Sent as the title when no song is playing.", "Live show", KText},
		{"rec_formats", "Recording formats", "", "flac", KText},
		{"rec_auto", "Record whenever the stream is on", "", "true", KBool},
		{"record_dir", "Recording folder", "Where air recordings are saved.", filepath.Join(home, "Music", "Station Recordings"), KText},
	}
}

type Config struct {
	path   string
	schema []Setting
	values map[string]string
}

func LoadConfig(dir string) (*Config, error) {
	c := &Config{path: filepath.Join(dir, "config.ini"), schema: settingsSchema(), values: map[string]string{}}
	for _, s := range c.schema {
		c.values[s.Key] = s.Default
	}
	f, err := os.Open(c.path)
	if os.IsNotExist(err) {
		return c, c.Save()
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			c.values[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return c, sc.Err()
}

// Save writes the settings file, readable by the owner only since it can
// hold the stream password. It is replaced in one step, so a crash while
// saving cannot leave half a file and lose the settings.
func (c *Config) Save() error {
	var b strings.Builder
	b.WriteString("# Station settings. You can also change these inside the program with the o key.\n")
	for _, s := range c.schema {
		fmt.Fprintf(&b, "\n# %s\n%s = %s\n", s.Help, s.Key, c.values[s.Key])
	}
	return writeAtomicMode(c.path, []byte(b.String()), 0o600)
}

func (c *Config) Str(k string) string { return c.values[k] }
func (c *Config) Bool(k string) bool  { return c.values[k] == "true" }
func (c *Config) Num(k string) float64 {
	f, err := strconv.ParseFloat(c.values[k], 64)
	if err != nil {
		return 0
	}
	return f
}
func (c *Config) Set(k, v string) { c.values[k] = v }
