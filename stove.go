// SPDX-License-Identifier: GPL-3.0-only
// Go port of src/nadare/backends/czn/auth.py from Nadare
// (https://github.com/frostlinuxdev/nadare), which is
// Copyright (C) 2026 CZN Launcher Lite contributors
// (https://github.com/yporoc/ChaosZeroNightmareLauncher-Lite) and Nadare contributors.
// The STOVE protocol (QR login, launcher-token refresh, gc/check) is their work.
//
//go:build linux

package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	apiBase      = "https://s-api.onstove.com"
	api          = "https://api.onstove.com"
	clientID     = "5faa0926311687ccc34a598d9640a48909a86a0e93afdf586ab088a3d01a93d3"
	callerID     = "STOVE_LAUNCHER_VER.3.2.30.737" // the official launcher's version; bump with STOVE
	gameID       = "STOVE_CHAOSZERO"
	marketGameID = "com.smilegate.chaoszero.stove.pc"
	defaultTTL   = 21599
)

var (
	errRelogin     = errors.New("STOVE wants a new login: run `czn login` again")
	errTerms       = errors.New("this account has not accepted the game's terms yet: open the game once with the official STOVE launcher and accept them")
	errMaintenance = errors.New("the game is under maintenance")
)

// ---- region (sent as gds_info) ----------------------------------------------

type gds struct {
	IsDefault  bool   `json:"is_default"`
	Nation     string `json:"nation"`
	Regulation string `json:"regulation"`
	Timezone   string `json:"timezone"`
	UTCOffset  int    `json:"utc_offset"`
	Lang       string `json:"lang"`
}

var gdpr = strings.Fields("AT BE BG HR CY CZ DK EE FI FR DE GR HU IE IT LV LT LU MT NL PL PT RO SK SI ES SE IS LI NO GB CH")

func detectGDS() gds {
	tz := strings.TrimPrefix(os.Getenv("TZ"), ":")
	if tz == "" {
		if p, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
			if _, after, ok := strings.Cut(p, "/zoneinfo/"); ok {
				tz = after
			}
		}
	}
	nation := ""
	for _, tab := range []string{"/usr/share/zoneinfo/zone1970.tab", "/usr/share/zoneinfo/zone.tab"} {
		f, err := os.Open(tab)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() && nation == "" {
			cols := strings.Split(sc.Text(), "\t")
			if len(cols) >= 3 && !strings.HasPrefix(cols[0], "#") && cols[2] == tz {
				nation = strings.Split(cols[0], ",")[0]
			}
		}
		f.Close()
		if nation != "" {
			break
		}
	}
	_, off := time.Now().Zone()
	offset := off / 60
	if nation == "" || tz == "" {
		tz, nation, offset = "Asia/Tokyo", "JP", 540
	}
	lang := strings.ToLower(os.Getenv("LANG"))
	if len(lang) >= 2 {
		lang = lang[:2]
	}
	if len(lang) != 2 || lang == "c" || strings.Trim(lang, "abcdefghijklmnopqrstuvwxyz") != "" {
		lang = "en"
	}
	reg := "ETC"
	for _, c := range gdpr {
		if c == nation {
			reg = "GDPR"
		}
	}
	return gds{false, nation, reg, tz, offset, lang}
}

// ---- local state ------------------------------------------------------------

type state struct {
	CallerDetail string `json:"caller_detail,omitempty"`
	MemberNo     string `json:"member_no,omitempty"`
	GUID         string `json:"guid,omitempty"`
}

func stateDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "czn-launch")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "czn-launch")
}

func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp") // 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func loadState() *state {
	s := &state{}
	if b, err := os.ReadFile(filepath.Join(stateDir(), "state.json")); err == nil {
		json.Unmarshal(b, s)
	}
	return s
}

func (s *state) save() error {
	b, _ := json.Marshal(s)
	return writePrivate(filepath.Join(stateDir(), "state.json"), b)
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func uuid4() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// ---- STOVE client -----------------------------------------------------------

type stove struct {
	st             *state
	gds            gds
	tid            string
	http           *http.Client
	launcherAccess string
	refresh        string // the launcher refresh token: the account credential; rotates on every use
	flat           map[string]string
	member         map[string]any
	gameAccess     string
	gameRefresh    string
	gameTTL        int
}

func newStove(st *state, refresh string) *stove {
	if st.CallerDetail == "" {
		st.CallerDetail = randHex(20) // install fingerprint, like HKCU\SOFTWARE\SGUP
		st.save()
	}
	return &stove{st: st, gds: detectGDS(), tid: uuid4(), http: newHTTPClient(), refresh: refresh}
}

// call sends one request with the official launcher's headers and returns the decoded envelope.
func (c *stove) call(method, rawURL string, query url.Values, body any, extra map[string]string) (map[string]any, int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rd = bytes.NewReader(b)
	}
	if query != nil {
		rawURL += "?" + query.Encode()
	}
	req, err := http.NewRequest(method, rawURL, rd)
	if err != nil {
		return nil, 0, err
	}
	h := map[string]string{
		"Accept":          "*/*",
		"Accept-Encoding": "deflate, gzip",
		"Accept-Language": "zh-CN",
		"Content-Type":    "application/json",
		"User-Agent":      "STOVEAPIClient/3.0",
		"Caller-ID":       callerID,
		"Caller-Detail":   c.st.CallerDetail,
		"X-Lang":          "zh-cn",
		"X-Nation":        c.gds.Nation,
		"X-Timezone":      c.gds.Timezone,
		"X-Utc-Offset":    strconv.Itoa(c.gds.UTCOffset),
		"Transaction-ID":  c.tid,
	}
	for k, v := range extra {
		h[k] = v
	}
	for k, v := range h {
		req.Header[k] = []string{v} // set directly: keeps the exact header casing
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("network: %w", err)
	}
	defer resp.Body.Close()
	var r io.Reader = resp.Body
	switch strings.ToLower(resp.Header.Get("Content-Encoding")) {
	case "gzip":
		if r, err = gzip.NewReader(resp.Body); err != nil {
			return nil, resp.StatusCode, err
		}
	case "deflate":
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, resp.StatusCode, err
		}
		if zr, err := zlib.NewReader(bytes.NewReader(raw)); err == nil {
			r = zr
		} else {
			r = flate.NewReader(bytes.NewReader(raw))
		}
	}
	dec := json.NewDecoder(io.LimitReader(r, 4<<20))
	dec.UseNumber()
	var data map[string]any
	if err := dec.Decode(&data); err != nil {
		// never print the body: it may carry a token
		return nil, resp.StatusCode, fmt.Errorf("%s: non-JSON response (HTTP %d)", rawURL, resp.StatusCode)
	}
	return data, resp.StatusCode, nil
}

func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

func obj(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func code(data map[string]any) string {
	c, ok := data["code"]
	if !ok || c == nil {
		return "0"
	}
	return str(c)
}

func check(data map[string]any, status int, what string) error {
	switch c := code(data); c {
	case "0":
		if _, has := data["code"]; !has && status >= 400 {
			return fmt.Errorf("[%s] HTTP %d", what, status)
		}
		return nil
	case "44010":
		return errRelogin
	default:
		return fmt.Errorf("[%s] code=%s msg=%s", what, c, str(data["message"]))
	}
}

var signinKeys = map[string]bool{
	"access_token": true, "refresh_token": true, "member_no": true, "guid": true, "user_id": true,
	"userId": true, "nickname": true, "expires_in": true, "expire_in": true, "country_cd": true,
	"account_type": true, "reg_dt": true, "birth_dt": true,
}

// applySignin takes the first occurrence of each interesting key anywhere in the response.
func (c *stove) applySignin(data map[string]any) {
	flat := map[string]string{}
	var walk func(any)
	walk = func(o any) {
		switch x := o.(type) {
		case map[string]any:
			for k, v := range x {
				switch v.(type) {
				case string, json.Number:
					if _, seen := flat[k]; signinKeys[k] && !seen {
						flat[k] = str(v)
					}
				case map[string]any, []any:
					walk(v)
				}
			}
		case []any:
			for _, v := range x {
				walk(v)
			}
		}
	}
	walk(data)
	if flat["access_token"] != "" {
		c.launcherAccess = flat["access_token"]
	}
	if flat["refresh_token"] != "" {
		c.refresh = flat["refresh_token"]
	}
	if c.st.MemberNo == "" && flat["member_no"] != "" {
		c.st.MemberNo = flat["member_no"]
	}
	if m := obj(obj(data["value"])["member"]); len(m) > 0 {
		c.member = m
	}
	c.flat = flat
}

// ---- QR login -----------------------------------------------------------------

func (c *stove) loginQR(onQR func(png []byte, link string), timeout time.Duration) error {
	data, status, err := c.call("POST", api+"/auth-secure/v1.0/qr", nil, map[string]any{
		"login_type": "QR_LOGIN_LAUNCHER", "gds_info": c.gds, "width": 180, "height": 180,
	}, nil)
	if err != nil {
		return err
	}
	if err := check(data, status, "qr_create"); err != nil {
		return err
	}
	v := obj(data["value"])
	sess, link := str(v["session"]), str(v["url"])
	if sess == "" {
		return errors.New("STOVE returned no QR session")
	}
	var png []byte
	if img := str(v["image"]); img != "" {
		png, _ = decodeB64(img)
	}
	if png == nil && link == "" {
		return errors.New("STOVE returned no QR code or login link")
	}
	onQR(png, link)

	last := ""
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		data, status, err := c.call("GET", api+"/auth-secure/v1.0/qr/status", url.Values{"session": {sess}}, nil, nil)
		if err != nil {
			return err
		}
		st := strings.ToLower(str(obj(data["value"])["status"]))
		if st == "" {
			if err := check(data, status, "qr_status"); err != nil {
				return err
			}
		}
		if st != last {
			fmt.Fprintf(os.Stderr, "  qr: %s\n", st)
			last = st
		}
		switch st {
		case "success", "complete", "completed", "done":
			return c.signinQR(sess)
		case "expired", "close", "closed", "cancel", "cancelled":
			return fmt.Errorf("QR login ended: %s", st)
		}
	}
	return errors.New("QR login timed out")
}

func (c *stove) signinQR(qrSession string) error {
	data, status, err := c.call("POST", apiBase+"/sign/v2.1/pc/signin", nil, map[string]any{
		"client_id": clientID, "service_id": "Launcher", "provider_cd": "QR",
		"provider_data": map[string]any{"qr_login_session": qrSession}, "gds_info": c.gds,
	}, nil)
	if err != nil {
		return err
	}
	if err := check(data, status, "signin"); err != nil {
		return err
	}
	c.st.MemberNo, c.st.GUID = "", "" // may be a different account than last time
	c.refresh = ""
	c.applySignin(data)
	if c.refresh == "" {
		return errors.New("STOVE sign-in returned no launcher credential")
	}
	return nil
}

// ---- refresh + game token -------------------------------------------------------

func (c *stove) renew() error {
	if c.refresh == "" {
		return errRelogin
	}
	data, status, err := c.call("POST", apiBase+"/sign/v2.1/pc/signin", nil, map[string]any{
		"client_id": clientID, "service_id": "Launcher", "provider_cd": "RT",
		"provider_data": map[string]any{"refresh_token": c.refresh}, "gds_info": c.gds,
	}, nil)
	if err != nil {
		return err
	}
	if code(data) == "44006" { // some accounts are refused the RT sign-in: use the PC refresh path
		data, status, err = c.call("POST", apiBase+"/sign/v2.0/pc/refresh", nil, map[string]any{
			"client_id": clientID, "service_id": "Launcher", "refresh_token": c.refresh,
			"is_default": c.gds.IsDefault, "nation": c.gds.Nation, "regulation": c.gds.Regulation,
			"timezone": c.gds.Timezone, "utc_offset": c.gds.UTCOffset, "lang": c.gds.Lang,
			"gds_info": c.gds,
		}, nil)
		if err != nil {
			return err
		}
		if err := check(data, status, "pc_refresh"); err != nil {
			return err
		}
		v := obj(data["value"])
		if str(v["access_token"]) == "" || str(v["refresh_token"]) == "" {
			return errors.New("PC refresh returned incomplete tokens")
		}
		mn := str(v["member_no"])
		if mn == "" {
			mn = str(obj(v["member"])["member_no"])
		}
		if c.st.MemberNo != "" && mn != "" && mn != c.st.MemberNo {
			return errRelogin
		}
	} else if err := check(data, status, "renew"); err != nil {
		return err
	}
	c.applySignin(data)
	return nil
}

func (c *stove) gameCheck() error {
	for attempt := 0; attempt < 2; attempt++ {
		data, _, err := c.call("POST", apiBase+"/gc/v1.4/check/"+gameID, nil, map[string]any{
			"device_info":         map[string]any{"device_key": c.tid},
			"gds_info":            c.gds,
			"skip_provider_check": false,
			"skip_session_check":  false,
		}, map[string]string{
			"Authorization": "bearer " + c.launcherAccess,
			"market-name":   "PC_MARKET",
			"Captcha-Token": "",
		})
		if err != nil {
			return err
		}
		switch cd := code(data); cd {
		case "0":
		case "70702":
			if attempt == 0 { // stale install fingerprint: rotate it and retry once
				c.st.CallerDetail = randHex(20)
				c.st.save()
				continue
			}
			return errors.New("gc/check failed (70702) after rotating the install id")
		case "44010":
			return errRelogin
		case "406401":
			return errTerms
		case "503100":
			return errMaintenance
		default:
			return fmt.Errorf("gc/check failed code=%s msg=%s", cd, str(data["message"]))
		}
		v := obj(data["value"])
		c.gameAccess, c.gameRefresh = str(v["access_token"]), str(v["refresh_token"])
		c.gameTTL = ttl(v["expires_in"], v["expire_in"])
		member := obj(v["member"])
		user := obj(v["user"])
		if len(user) == 0 {
			user = obj(member["user"])
		}
		if len(member) > 0 {
			c.member = member
		}
		for _, g := range []any{user["user_id"], user["userId"], member["guid"]} {
			if s := str(g); s != "" {
				c.st.GUID = s
				break
			}
		}
		if s := str(member["member_no"]); s != "" {
			c.st.MemberNo = s
		}
		if c.gameAccess == "" {
			return errors.New("gc/check returned no game token")
		}
		c.st.save()
		return nil
	}
	return errors.New("gc/check failed")
}

func ttl(raw ...any) int {
	for _, v := range raw {
		n, err := strconv.Atoi(strings.TrimSpace(str(v)))
		if err != nil {
			continue
		}
		if n > 7*86400 {
			n /= 1000
		}
		if n >= 60 && n <= 7*86400 {
			return n
		}
	}
	return defaultTTL
}

// sessionJSON is what the official launcher hands the game through the pipe.
func (c *stove) sessionJSON() []byte {
	m := c.member
	if m == nil {
		m = map[string]any{}
	}
	nick := ""
	for _, v := range []any{m["nickname"], m["member_nickname"], c.flat["nickname"]} {
		if s := strings.TrimSpace(str(v)); s != "" {
			nick = s
			break
		}
	}
	if nick == "" {
		nick = "0"
	}
	country := str(m["country_cd"])
	if country == "" {
		country = c.gds.Nation
	}
	memberNo := c.st.MemberNo
	if memberNo == "" {
		memberNo = "0"
	}
	nowMs := time.Now().UnixMilli()
	expMs := int64(c.gameTTL) * 1000
	fields := [][2]string{
		{"caller_id", callerID},
		{"caller_detail", c.st.CallerDetail},
		{"game_id", gameID},
		{"market_game_id", marketGameID},
		{"env", "live"},
		{"game_type", "ONLINE"},
		{"heartbeat_interval", "300"},
		{"playtime_interval", "1800"},
		{"playtime_retry_interval", "300"},
		{"exit_when_launcher_yn", "y"},
		{"ref_session_id", uuid4()},
		{"ref_source_type", "stove_launcher"},
		{"uuid", ""},
		{"service_protocol", "game"},
		{"studio_game_yn", "n"},
		{"gds_isdefault_yn", "n"},
		{"gds_nation", c.gds.Nation},
		{"gds_regulation", c.gds.Regulation},
		{"gds_timezone", c.gds.Timezone},
		{"gds_utcoffset", strconv.Itoa(c.gds.UTCOffset)},
		{"language", c.gds.Lang},
		{"gds_language", c.gds.Lang},
		{"access_token", c.gameAccess},
		{"refresh_token", c.gameRefresh},
		{"expire_in", strconv.Itoa(c.gameTTL)},
		{"expires_in", strconv.FormatInt(expMs, 10)},
		{"expire_time", strconv.FormatInt(nowMs+expMs, 10)},
		{"account_type", "11"},
		{"guid", c.st.GUID},
		{"cloud_saving_path", ""},
		{"provider_cd", "SO"},
		{"country_cd", country},
		{"member_no", memberNo},
		{"member_nickname", nick},
		{"person_verify_yn", "n"},
		{"parent_verify_yn", "n"},
		{"email_verify_yn", "y"},
		{"reg_dt", str(m["reg_dt"])},
		{"birth_dt", str(m["birth_dt"])},
		{"streaming_yn", "n"},
	}
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f[0])
		v, _ := json.Marshal(f[1])
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes()
}
