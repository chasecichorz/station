package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Marks are per-track cue points, in seconds from the start of the file.
type Marks struct {
	Start float64 `json:",omitempty"`
	Intro float64 `json:",omitempty"`
	Segue float64 `json:",omitempty"`
}

type Track struct {
	Path     string
	Artist   string `json:",omitempty"`
	Title    string `json:",omitempty"`
	Album    string `json:",omitempty"`
	Duration float64
	Size     int64
	MTime    int64
}

// Name is how the track is announced.
func (t *Track) Name() string {
	title := t.Title
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(t.Path), filepath.Ext(t.Path))
	}
	if t.Artist != "" {
		return t.Artist + " - " + title
	}
	return title
}

var audioExt = map[string]bool{".mp3": true, ".flac": true, ".ogg": true, ".opus": true,
	".wav": true, ".m4a": true, ".aac": true, ".wma": true, ".aiff": true, ".aif": true}

type Library struct {
	mu     sync.Mutex
	dir    string
	tracks map[string]*Track
	marks  map[string]Marks
}

func OpenLibrary(dir string) *Library {
	l := &Library{dir: dir, tracks: map[string]*Track{}, marks: map[string]Marks{}}
	if b, err := os.ReadFile(filepath.Join(dir, "library.json")); err == nil {
		var list []*Track
		if json.Unmarshal(b, &list) == nil {
			for _, t := range list {
				l.tracks[t.Path] = t
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "marks.json")); err == nil {
		json.Unmarshal(b, &l.marks)
	}
	return l
}

func (l *Library) save() error {
	l.mu.Lock()
	list := make([]*Track, 0, len(l.tracks))
	for _, t := range l.tracks {
		list = append(list, t)
	}
	l.mu.Unlock()
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(l.dir, "library.json"), b)
}

func writeAtomic(path string, b []byte) error { return writeAtomicMode(path, b, 0o644) }

// writeAtomicMode replaces a file in one step: the new contents are written
// beside it, pushed to the disk, then moved into place. A crash or power cut
// leaves either the old file or the new one, never half of one.
func writeAtomicMode(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	os.Remove(tmp) // An old one could have looser permissions.
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func (l *Library) Marks(path string) Marks {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.marks[path]
}

func (l *Library) SetMarks(path string, m Marks) error {
	l.mu.Lock()
	if m == (Marks{}) {
		delete(l.marks, path)
	} else {
		l.marks[path] = m
	}
	b, err := json.MarshalIndent(l.marks, "", " ")
	l.mu.Unlock()
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(l.dir, "marks.json"), b)
}

func (l *Library) Count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.tracks)
}

func (l *Library) Get(path string) *Track {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tracks[path]
}

// Probe reads a file's length and tags with ffprobe.
func Probe(path string) (*Track, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "format=duration:format_tags:stream=codec_type,duration:stream_tags",
		"-of", "json", path).Output()
	if err != nil {
		return nil, fmt.Errorf("cannot read %s", filepath.Base(path))
	}
	var r struct {
		Format struct {
			Duration string
			Tags     map[string]string
		}
		Streams []struct {
			Codec_type string
			Duration   string
			Tags       map[string]string
		}
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, err
	}
	if len(r.Streams) == 0 {
		return nil, errors.New("no audio in " + filepath.Base(path))
	}
	tags := map[string]string{}
	for k, v := range r.Streams[0].Tags {
		tags[strings.ToLower(k)] = v
	}
	for k, v := range r.Format.Tags {
		tags[strings.ToLower(k)] = v
	}
	d, _ := strconv.ParseFloat(r.Format.Duration, 64)
	if d == 0 {
		d, _ = strconv.ParseFloat(r.Streams[0].Duration, 64)
	}
	return &Track{Path: path, Artist: tags["artist"], Title: tags["title"], Album: tags["album"],
		Duration: d, Size: st.Size(), MTime: st.ModTime().Unix()}, nil
}

// under reports whether path is inside dir.
func under(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Scan walks the folders, keeping cached entries for unchanged files and
// forgetting files that are gone.
//
// A folder that is missing, or has no music in it at all, is most likely a
// drive that is not connected: an empty mount point looks just like that. Its
// tracks are kept as they were, and the folder is returned in absent.
func (l *Library) Scan(dirs []string) (found, failed int, absent []string) {
	var paths []string
	for _, d := range dirs {
		n := len(paths)
		filepath.WalkDir(d, func(p string, e os.DirEntry, err error) error {
			if err == nil && !e.IsDir() && audioExt[strings.ToLower(filepath.Ext(p))] {
				paths = append(paths, p)
			}
			return nil
		})
		if len(paths) == n {
			absent = append(absent, d)
		}
	}
	results := make(map[string]*Track, len(paths))
	var mu sync.Mutex
	var wg sync.WaitGroup
	work := make(chan string)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range work {
				t := l.Get(p)
				st, err := os.Stat(p)
				if t == nil || err != nil || t.Size != st.Size() || t.MTime != st.ModTime().Unix() {
					t, _ = Probe(p)
				}
				mu.Lock()
				if t != nil {
					results[p] = t
				} else {
					failed++
				}
				mu.Unlock()
			}
		}()
	}
	for _, p := range paths {
		work <- p
	}
	close(work)
	wg.Wait()
	l.mu.Lock()
	kept := false
	for p, t := range l.tracks {
		for _, d := range absent {
			if under(p, d) {
				results[p] = t
				kept = true
				break
			}
		}
	}
	l.tracks = results
	l.mu.Unlock()
	if !kept {
		absent = nil // Nothing was known there anyway: no need to mention it.
	}
	l.save()
	return len(results), failed, absent
}

// Search matches every word of the query against artist, title, album and
// file name. An empty query returns everything.
func (l *Library) Search(q string) []*Track {
	words := strings.Fields(strings.ToLower(q))
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []*Track
next:
	for _, t := range l.tracks {
		hay := strings.ToLower(t.Artist + " " + t.Title + " " + t.Album + " " + filepath.Base(t.Path))
		for _, w := range words {
			if !strings.Contains(hay, w) {
				continue next
			}
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := strings.ToLower(out[i].Name()), strings.ToLower(out[j].Name())
		if a != b {
			return a < b
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// Resolve turns paths into tracks in order, using the library when possible.
// Paths that cannot be read are counted in missing.
func (l *Library) Resolve(paths []string) (tracks []*Track, missing int) {
	for _, t := range l.ResolveEach(paths) {
		if t != nil {
			tracks = append(tracks, t)
		} else {
			missing++
		}
	}
	return tracks, missing
}

// ResolveEach is Resolve keeping each path's place: the result has one entry
// for every path, nil where the file cannot be read.
//
// What the library remembers is used as long as the file has not changed. A
// file replaced since the last scan is read again, so its length is right.
func (l *Library) ResolveEach(paths []string) []*Track {
	res := make([]*Track, len(paths))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, p := range paths {
		if t := l.Get(p); t != nil {
			st, err := os.Stat(p)
			if err != nil || (t.Size == st.Size() && t.MTime == st.ModTime().Unix()) {
				res[i] = t
				continue
			}
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			res[i], _ = Probe(p)
		}()
	}
	wg.Wait()
	return res
}

// ReadM3U lists the files in a playlist. Relative paths are taken from the
// playlist's own folder.
func ReadM3U(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(strings.TrimPrefix(string(b), "\ufeff"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		if !filepath.IsAbs(line) {
			line = filepath.Join(filepath.Dir(path), line)
		}
		out = append(out, line)
	}
	return out, nil
}

func WriteM3U(path string, tracks []*Track) error {
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	for _, t := range tracks {
		fmt.Fprintf(&b, "#EXTINF:%d,%s\n%s\n", int(t.Duration), t.Name(), t.Path)
	}
	return writeAtomic(path, []byte(b.String()))
}
