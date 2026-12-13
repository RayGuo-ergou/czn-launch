// SPDX-License-Identifier: GPL-3.0-only
// Go port of the core of src/nadare/backends/czn/update.py from Nadare
// (Copyright (C) 2026 czn-linux contributors, Nadare contributors): STOVE's
// "dpms" download protocol, so the game's client files update without STOVE.
//
//go:build linux

package main

import (
	"compress/gzip"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// dlBase is STOVE's download server for the game.
var dlBase = "https://chaoszero-dl.game.onstove.com/game/dpms_" + gameID

const (
	maxProbes = 200
	workers   = 4
)

var (
	errGameRunning = errors.New("the game is running; close it first")
	md5RE          = regexp.MustCompile(`\A[0-9a-fA-F]{32}\z`)
	tokenRE        = regexp.MustCompile(`\A[0-9A-Za-z_.-]{1,64}\z`)
	prereqPrefixes = []string{"vcredist", "directx", "dotnet", "ueprereq", "addons"}
)

type fileRow struct {
	path, verFolder, chunk, md5u, md5p string
	usize                              int64
}

type updater struct {
	gameDir string
	client  *http.Client
	headers map[string]string
}

func newUpdater(gameDir string) *updater {
	st := loadState()
	if st.CallerDetail == "" {
		st.CallerDetail = randHex(20)
		st.save()
	}
	c := newHTTPClient()
	c.Timeout = 30 * time.Minute // whole-file downloads
	return &updater{gameDir, c, map[string]string{
		"caller-id":     callerID,
		"caller-detail": st.CallerDetail,
		"User-Agent":    "STOVEAPIClient/3.0",
		"Accept":        "*/*",
	}}
}

func (u *updater) get(url string) (*http.Response, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range u.headers {
		req.Header[k] = []string{v}
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d for %s", resp.StatusCode, url)
	}
	return resp, nil
}

func manifestURL(n int) string { return fmt.Sprintf("%s/%s_%d.json", dlBase, gameID, n) }

func (u *updater) exists(n int) bool {
	resp, err := u.get(manifestURL(n))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// latest probes upward from the installed version, five at a time, until a window has no hit.
func (u *updater) latest(installed int) int {
	latest := 0
	if u.exists(installed) {
		latest = installed
	}
	for v, probes := installed, 1; probes < maxProbes; {
		hits := make([]bool, 5)
		var wg sync.WaitGroup
		for i := range hits {
			wg.Add(1)
			go func(i int) { defer wg.Done(); hits[i] = u.exists(v + 1 + i) }(i)
		}
		wg.Wait()
		probes += 5
		found := 0
		for i, hit := range hits {
			if hit {
				found = v + 1 + i
			}
		}
		if found == 0 {
			break
		}
		latest, v = found, found
	}
	return latest
}

// ---- the installed version (STOVE's .upf marker) --------------------------------

func (u *updater) upfPath() string {
	return filepath.Join(u.gameDir, "combinedata_manifest", "GameManifest_"+gameID+".upf")
}

func (u *updater) localVersion() int {
	b, err := os.ReadFile(u.upfPath())
	if err != nil {
		return 0
	}
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if dec.Decode(&m) != nil {
		return 0
	}
	n, _ := strconv.Atoi(str(m["local_version"]))
	return n
}

func (u *updater) writeLocalVersion(v int) error {
	m := map[string]any{}
	if b, err := os.ReadFile(u.upfPath()); err == nil {
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.UseNumber()
		dec.Decode(&m)
	}
	m["local_version"] = v
	if _, ok := m["game_id"]; !ok {
		m["game_id"] = gameID
	}
	b, _ := json.MarshalIndent(m, "", "    ")
	return writeFileAtomic(u.upfPath(), b, 0o644)
}

// ---- manifest -------------------------------------------------------------------

// safePath maps a manifest path ("/bin/x.exe") into the game folder, refusing anything
// that could escape it.
func (u *updater) safePath(p string) (string, error) {
	p = strings.TrimPrefix(strings.TrimSpace(strings.ReplaceAll(p, `\`, "/")), "/")
	clean := filepath.Clean(p)
	if p == "" || clean == "." || filepath.IsAbs(clean) || strings.Contains(clean, ":") ||
		clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("unsafe path in manifest: %q", p)
	}
	return filepath.Join(u.gameDir, clean), nil
}

func (u *updater) fetchManifest(n int) (files []fileRow, dirs []string, version int, err error) {
	resp, err := u.get(manifestURL(n))
	if err != nil {
		return nil, nil, 0, err
	}
	defer resp.Body.Close()
	var m struct {
		Files     []string    `json:"files"`
		VersionNo json.Number `json:"version_no"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&m); err != nil || len(m.Files) == 0 {
		return nil, nil, 0, errors.New("the manifest has no file list (maintenance?)")
	}
	version = n
	if m.VersionNo != "" {
		if version, err = strconv.Atoi(m.VersionNo.String()); err != nil {
			return nil, nil, 0, errors.New("the manifest's version is not a number")
		}
	}
	for _, row := range m.Files {
		p := strings.Split(row, "|")
		for i := range p {
			p[i] = strings.TrimSpace(p[i])
		}
		if len(p) < 3 {
			continue
		}
		if p[1] == "D" {
			dirs = append(dirs, p[2])
			continue
		}
		if p[1] != "F" || len(p) < 10 {
			continue
		}
		lower := strings.ToLower(strings.TrimPrefix(p[2], "/"))
		skip := false
		for _, pre := range prereqPrefixes {
			skip = skip || strings.HasPrefix(lower, pre)
		}
		if skip {
			continue
		}
		size, err := strconv.ParseInt(p[6], 10, 64)
		if err != nil && p[6] != "" {
			return nil, nil, 0, fmt.Errorf("bad size in manifest: %q", p[6])
		}
		if !md5RE.MatchString(p[8]) || !md5RE.MatchString(p[9]) {
			return nil, nil, 0, fmt.Errorf("manifest has no valid md5 for %s", p[2])
		}
		if !tokenRE.MatchString(p[3]) || !tokenRE.MatchString(p[4]) {
			return nil, nil, 0, fmt.Errorf("manifest has no valid chunk name for %s", p[2])
		}
		files = append(files, fileRow{p[2], p[3], p[4], strings.ToLower(p[8]), strings.ToLower(p[9]), size})
	}
	if len(files) == 0 {
		return nil, nil, 0, errors.New("the manifest lists no game files")
	}
	return files, dirs, version, nil
}

// ---- which files differ (md5, with a stat cache so unchanged files aren't re-hashed) --

type statEntry struct {
	MD5   string `json:"md5"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime_ns"`
}

func statCachePath() string { return filepath.Join(stateDir(), "verified-files.json") }

func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (u *updater) plan(files []fileRow, full bool) ([]fileRow, error) {
	cache := map[string]statEntry{}
	if b, err := os.ReadFile(statCachePath()); err == nil && !full {
		json.Unmarshal(b, &cache)
	}
	verified := map[string]statEntry{}
	var todo []fileRow
	for _, f := range files {
		dst, err := u.safePath(f.path)
		if err != nil {
			return nil, err
		}
		fi, err := os.Stat(dst)
		if err != nil {
			todo = append(todo, f)
			continue
		}
		entry := statEntry{f.md5u, fi.Size(), fi.ModTime().UnixNano()}
		if cache[dst] == entry {
			verified[dst] = entry
			continue
		}
		if sum, err := fileMD5(dst); err == nil && sum == f.md5u {
			verified[dst] = entry
			continue
		}
		todo = append(todo, f)
	}
	b, _ := json.Marshal(verified)
	writePrivate(statCachePath(), b)
	return todo, nil
}

// ---- download -------------------------------------------------------------------

type hashReader struct {
	r io.Reader
	h hash.Hash
}

func (h *hashReader) Read(p []byte) (int, error) {
	n, err := h.r.Read(p)
	h.h.Write(p[:n])
	return n, err
}

// fetch downloads one gzip chunk and writes the unpacked file, checking both md5s
// before the new file replaces the old one.
func (u *updater) fetch(f fileRow) error {
	dst, err := u.safePath(f.path)
	if err != nil {
		return err
	}
	resp, err := u.get(fmt.Sprintf("%s/v%s/%s.gz", dlBase, f.verFolder, f.chunk))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".*.part")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed

	packed := &hashReader{io.LimitReader(resp.Body, f.usize+f.usize/8+(4<<20)), md5.New()}
	gz, err := gzip.NewReader(packed)
	if err != nil {
		tmp.Close()
		return fmt.Errorf("%s: not a gzip chunk", f.path)
	}
	unpacked := md5.New()
	n, err := io.Copy(io.MultiWriter(tmp, unpacked), io.LimitReader(gz, f.usize+1))
	io.Copy(io.Discard, packed) // hash the packed bytes to the end
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", f.path, err)
	case f.usize > 0 && n != f.usize:
		return fmt.Errorf("%s: size %d, expected %d", f.path, n, f.usize)
	case hex.EncodeToString(packed.h.Sum(nil)) != f.md5p:
		return fmt.Errorf("%s: download corrupted (packed md5)", f.path)
	case hex.EncodeToString(unpacked.Sum(nil)) != f.md5u:
		return fmt.Errorf("%s: download corrupted (md5)", f.path)
	}
	os.Chmod(tmp.Name(), 0o644)
	return os.Rename(tmp.Name(), dst)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := writePrivate(path, data); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// gameRunning: any of this user's processes running the game's exe.
func gameRunning() bool {
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range procs {
		if fi, err := os.Stat(filepath.Dir(p)); err != nil || !ownedByMe(fi) {
			continue
		}
		b, err := os.ReadFile(p)
		if err == nil && strings.Contains(strings.ToLower(string(b)), gameExe) {
			return true
		}
	}
	return false
}

// ---- the whole update -------------------------------------------------------------

// update brings the client files up to the latest version. full re-hashes every file.
func (u *updater) update(full bool) error {
	installed := u.localVersion()
	if installed == 0 {
		return fmt.Errorf("no installed version found in %s; update once with STOVE", u.upfPath())
	}
	target := u.latest(installed)
	if target == 0 {
		return errors.New("cannot reach the update server")
	}
	fmt.Printf("czn: installed v%d, latest v%d\n", installed, target)
	if target < installed {
		return errors.New("no published version >= the installed one; the server may have changed")
	}
	files, dirs, version, err := u.fetchManifest(target)
	if err != nil {
		return err
	}
	todo, err := u.plan(files, full)
	if err != nil {
		return err
	}
	if len(todo) == 0 {
		if version != installed {
			return u.writeLocalVersion(version)
		}
		fmt.Println("czn: game files are up to date")
		return nil
	}
	if gameRunning() {
		return errGameRunning
	}
	var total int64
	for _, f := range todo {
		total += f.usize
	}
	fmt.Printf("czn: updating %d file(s), %.1f MB\n", len(todo), float64(total)/1e6)
	for _, d := range dirs {
		if p, err := u.safePath(d); err == nil {
			os.MkdirAll(p, 0o755)
		}
	}

	jobs := make(chan fileRow)
	errs := make(chan error, len(todo))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range jobs {
				err := u.fetch(f)
				if err == nil {
					fmt.Println("  ok", f.path)
				}
				errs <- err
			}
		}()
	}
	for _, f := range todo {
		jobs <- f
	}
	close(jobs)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return err // the marker stays old, so the next run retries
		}
	}
	if err := u.writeLocalVersion(version); err != nil {
		return err
	}
	u.plan(files, false) // record the new files as verified
	fmt.Printf("czn: updated to v%d\n", version)
	return nil
}

func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
