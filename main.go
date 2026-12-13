// SPDX-License-Identifier: GPL-3.0-only
//
//go:build linux

// czn: start Chaos Zero Nightmare from Steam/Proton without the STOVE launcher.
//
//	czn login             QR login, once (run it in a terminal)
//	czn run %command%     Steam launch option: updates the game, then starts it
//	czn update [--full]   update the game files only (needs CZN_PREFIX or CZN_GAME_DIR)
//	czn logout            forget the saved login
package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const gameExe = "ssr-stove-shield.exe"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "login":
		err = cmdLogin()
	case "run":
		if len(os.Args) < 3 {
			usage()
		}
		err = cmdRun(os.Args[2:])
	case "update":
		err = cmdUpdate(len(os.Args) > 2 && os.Args[2] == "--full")
	case "logout":
		err = deleteCredential()
		os.Remove(filepath.Join(stateDir(), "state.json"))
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "czn:", err)
		if errors.Is(err, errRelogin) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

func usage() {
	os.Stderr.WriteString("usage: czn login | czn run %command% | czn update [--full] | czn logout\n")
	os.Exit(2)
}

func decodeB64(s string) ([]byte, error) {
	if _, after, ok := strings.Cut(s, "base64,"); ok { // data: URL
		s = after
	}
	return base64.StdEncoding.DecodeString(strings.TrimSpace(s))
}

// ---- the saved login ----------------------------------------------------------
// The STOVE refresh token is the account credential and changes on every use, so it
// is saved again after every run. It goes in the desktop keyring through secret-tool
// (libsecret) when that is installed, otherwise in a 0600 file.

type credential struct {
	RefreshToken string `json:"refresh_token"`
	MemberNo     string `json:"member_no"`
}

var keyringAttrs = []string{"app", "czn-launch", "item", "stove-login"}

func credFile() string { return filepath.Join(stateDir(), "credential.json") }

func haveSecretTool() bool {
	_, err := exec.LookPath("secret-tool")
	return err == nil
}

func loadCredential() (credential, error) {
	var c credential
	var raw []byte
	if haveSecretTool() {
		out, err := exec.Command("secret-tool", append([]string{"lookup"}, keyringAttrs...)...).Output()
		if err == nil && len(out) > 0 {
			raw = out
		}
	}
	if raw == nil {
		b, err := os.ReadFile(credFile())
		if err != nil {
			return c, errRelogin
		}
		raw = b
	}
	if json.Unmarshal(raw, &c) != nil || c.RefreshToken == "" {
		return c, errRelogin
	}
	return c, nil
}

func saveCredential(c credential) error {
	b, _ := json.Marshal(c)
	if haveSecretTool() {
		cmd := exec.Command("secret-tool", append([]string{"store", "--label=czn-launch STOVE login"}, keyringAttrs...)...)
		cmd.Stdin = strings.NewReader(string(b))
		if err := cmd.Run(); err == nil {
			os.Remove(credFile())
			return nil
		}
		fmt.Fprintln(os.Stderr, "czn: keyring not available, saving the login to", credFile())
	}
	return writePrivate(credFile(), b)
}

func deleteCredential() error {
	if haveSecretTool() {
		exec.Command("secret-tool", append([]string{"clear"}, keyringAttrs...)...).Run()
	}
	if err := os.Remove(credFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ---- login --------------------------------------------------------------------

func cmdLogin() error {
	st := loadState()
	c := newStove(st, "")
	err := c.loginQR(func(png []byte, link string) {
		fmt.Println("Scan the QR code with the STOVE mobile app.")
		if png != nil {
			path := filepath.Join(os.TempDir(), "czn-qr.png")
			if writePrivate(path, png) == nil {
				fmt.Println("QR image:", path)
				exec.Command("xdg-open", path).Start()
			}
		}
		if link != "" {
			fmt.Println("Or open this link in the STOVE app:", link)
		}
		fmt.Println("Waiting up to 3 minutes...")
	}, 3*time.Minute)
	if err != nil {
		return err
	}
	os.Remove(filepath.Join(os.TempDir(), "czn-qr.png"))
	if err := saveCredential(credential{c.refresh, st.MemberNo}); err != nil {
		return err
	}
	// Check that a game token can be made right away (this also rotates the credential).
	if err := c.renew(); err != nil {
		return err
	}
	if err := saveCredential(credential{c.refresh, st.MemberNo}); err != nil {
		return err
	}
	if err := c.gameCheck(); err != nil {
		return err
	}
	st.save()
	fmt.Println("Logged in. Steam launch option:  " + exePath() + " run %command%")
	return nil
}

// ---- run (Steam launch option) ------------------------------------------------

func exePath() string {
	p, err := os.Executable()
	if err != nil {
		return "czn"
	}
	return p
}

// winPath gives the Wine path of a file: C:\... inside the prefix's drive_c, Z:\... elsewhere.
func winPath(pfx, path string) string {
	if rel, err := filepath.Rel(filepath.Join(pfx, "drive_c"), path); err == nil && !strings.HasPrefix(rel, "..") {
		return `C:\` + strings.ReplaceAll(rel, "/", `\`)
	}
	return "Z:" + strings.ReplaceAll(path, "/", `\`)
}

func findGame(pfx string) (string, error) {
	if d := os.Getenv("CZN_GAME_DIR"); d != "" {
		p := filepath.Join(d, "bin", gameExe)
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("CZN_GAME_DIR: %s not found", p)
		}
		return p, nil
	}
	found := ""
	root := filepath.Join(pfx, "drive_c")
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return fs.SkipDir
		}
		if d.IsDir() && (p == filepath.Join(root, "windows") || p == filepath.Join(root, "users")) {
			return fs.SkipDir
		}
		if !d.IsDir() && strings.EqualFold(d.Name(), gameExe) && strings.EqualFold(filepath.Base(filepath.Dir(p)), "bin") {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	if found == "" {
		return "", fmt.Errorf("%s not found under %s (set CZN_GAME_DIR to the folder that holds bin\\%s)", gameExe, root, gameExe)
	}
	return found, nil
}

// prefix is the Wine prefix: Steam's when started by Steam, else CZN_PREFIX.
func prefix() (string, error) {
	if p := os.Getenv("CZN_PREFIX"); p != "" {
		return p, nil
	}
	if compat := os.Getenv("STEAM_COMPAT_DATA_PATH"); compat != "" {
		return filepath.Join(compat, "pfx"), nil
	}
	return "", errors.New("set CZN_PREFIX to the Proton prefix (the folder that holds drive_c)")
}

func cmdUpdate(full bool) error {
	pfx, err := prefix()
	if err != nil && os.Getenv("CZN_GAME_DIR") == "" {
		return err
	}
	shield, err := findGame(pfx)
	if err != nil {
		return err
	}
	return newUpdater(filepath.Dir(filepath.Dir(shield))).update(full)
}

func cmdRun(command []string) error {
	pfx, err := prefix()
	if err != nil {
		return err
	}
	shield, err := findGame(pfx)
	if err != nil {
		return err
	}
	gameDir := filepath.Dir(filepath.Dir(shield))

	// Update the client files first, as STOVE would. If that fails (offline, server
	// change), start the installed version anyway. CZN_SKIP_UPDATE=1 skips it.
	if os.Getenv("CZN_SKIP_UPDATE") != "1" {
		if err := newUpdater(gameDir).update(false); errors.Is(err, errGameRunning) {
			return err
		} else if err != nil {
			fmt.Fprintln(os.Stderr, "czn: update failed, starting the installed version:", err)
		}
	}
	stub := filepath.Join(filepath.Dir(exePath()), "czn-stub.exe")
	if _, err := os.Stat(stub); err != nil {
		return fmt.Errorf("%s not found: put czn-stub.exe next to czn", stub)
	}

	// Steam's %command% ends with the program it would start (the STOVE launcher):
	// run the stub there instead, and drop that program's arguments.
	at := -1
	for i, a := range command {
		if strings.HasSuffix(strings.ToLower(a), ".exe") {
			at = i
		}
	}
	if at < 0 {
		return errors.New("no .exe found in the Steam command")
	}

	// Fresh game token right before the start.
	cred, err := loadCredential()
	if err != nil {
		return err
	}
	st := loadState()
	if st.MemberNo == "" {
		st.MemberNo = cred.MemberNo
	}
	c := newStove(st, cred.RefreshToken)
	err = c.renew()
	if c.refresh != cred.RefreshToken && c.refresh != "" {
		if serr := saveCredential(credential{c.refresh, st.MemberNo}); serr != nil {
			return fmt.Errorf("could not save the rotated login: %w", serr)
		}
	}
	if err != nil {
		return err
	}
	if err := c.gameCheck(); err != nil {
		return err
	}

	session := filepath.Join(pfx, "drive_c", "czn_session.json")
	if err := writePrivate(session, c.sessionJSON()); err != nil {
		return err
	}
	defer os.Remove(session) // the stub deletes it on start; this covers a failed start

	argv := append(append([]string{}, command[:at]...),
		stub, winPath(pfx, session), "--launch", winPath(pfx, shield), winPath(pfx, gameDir))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			os.Remove(session)
			os.Exit(ee.ExitCode())
		}
		return err
	}
	return nil
}
