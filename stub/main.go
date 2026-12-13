// SPDX-License-Identifier: GPL-3.0-or-later
// Trimmed from Nadare's stub/pcsdk-go (Copyright (C) 2026 Nadare contributors),
// rewritten to use only Go's standard library.
//
//go:build windows

// czn-stub.exe: stands in for STOVE inside the Proton prefix. The game's
// BaseSDK.dll connects to a named pipe and expects a launcher to hand it the
// session; this program is that launcher.
//
//	czn-stub.exe <session.json> --launch <game.exe> <cwd>
//
// Wire protocol:
//
//	game -> 1000  {"value":{"publicKey":<b64 SPKI>,...}}
//	stub -> 2000  b64(RSA-PKCS1(publicKey, {"aesKey":"<32 hex>"})), 72-col wrapped
//	stub -> 2001  HEXUPPER(AES-256-CBC(aesKey, iv=aesKey[:16], PKCS7(session)))
//	game -> 1001  heartbeat every ~5 s (no reply)
package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	pipeName   = `\\.\pipe\15BADE76-0E87-422B-A75B-B2049FE5F5F5\STOVE_CHAOSZERO`
	maxSession = 64 << 10

	pipeAccessDuplex        = 0x3
	pipeRejectRemoteClients = 0x8
	pipeUnlimitedInstances  = 255
	errorPipeConnected      = 535
)

var (
	kernel32             = syscall.NewLazyDLL("kernel32.dll")
	procCreateNamedPipeW = kernel32.NewProc("CreateNamedPipeW")
	procConnectNamedPipe = kernel32.NewProc("ConnectNamedPipe")
	procDisconnectPipe   = kernel32.NewProc("DisconnectNamedPipe")

	session   []byte
	connected atomic.Bool
	accepted  atomic.Bool
)

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "[czn-stub] "+format+"\n", a...)
}

func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// ---- protocol ---------------------------------------------------------------

func frame(id uint16, body string) []byte {
	total := len(body) + 4
	out := []byte{byte(total), byte(total >> 8), byte(id), byte(id >> 8)}
	return append(out, body...)
}

func findJSONString(payload []byte, key string) (string, bool) {
	if i := bytes.IndexByte(payload, 0); i >= 0 {
		payload = payload[:i]
	}
	pat := []byte(`"` + key + `"`)
	i := bytes.Index(payload, pat)
	if i < 0 {
		return "", false
	}
	s := payload[i+len(pat):]
	c := bytes.IndexByte(s, ':')
	if c < 0 {
		return "", false
	}
	s = bytes.TrimLeft(s[c+1:], " \t")
	if len(s) == 0 || s[0] != '"' {
		return "", false
	}
	s = s[1:]
	end := bytes.IndexByte(s, '"')
	if end < 0 {
		return "", false
	}
	return string(s[:end]), true
}

func reply(value string) string {
	return `{"code":0,"message":"Success","value":"` + value + `"}`
}

func value2000(pubB64, aesKey string) (string, error) {
	clean := strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "", `\n`, "").Replace(pubB64)
	der, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		return "", errors.New("public key is not base64")
	}
	pubAny, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return "", errors.New("public key is not SPKI")
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return "", errors.New("public key is not RSA")
	}
	ct, err := rsa.EncryptPKCS1v15(rand.Reader, pub, []byte(`{"aesKey":"`+aesKey+`"}`))
	if err != nil {
		return "", err
	}
	b64 := base64.StdEncoding.EncodeToString(ct)
	var b strings.Builder
	for i := 0; i < len(b64); i += 72 {
		b.WriteString(b64[i:min(i+72, len(b64))])
		b.WriteString(`\n`) // a literal backslash-n, JSON-escaped below
	}
	return strings.ReplaceAll(b.String(), `\`, `\\`), nil
}

func value2001(aesKey string, sess []byte) (string, error) {
	key := []byte(aesKey[:32])
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	pad := 16 - len(sess)%16
	plain := append(append([]byte{}, sess...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	defer wipe(plain)
	out := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, key[:16]).CryptBlocks(out, plain)
	return strings.ToUpper(hex.EncodeToString(out)), nil
}

// ---- pipe server ------------------------------------------------------------

func createPipe() (syscall.Handle, error) {
	name, _ := syscall.UTF16PtrFromString(pipeName)
	r, _, err := procCreateNamedPipeW.Call(uintptr(unsafe.Pointer(name)),
		pipeAccessDuplex, pipeRejectRemoteClients, pipeUnlimitedInstances,
		65536, 65536, 0, 0)
	h := syscall.Handle(r)
	if h == syscall.InvalidHandle {
		return 0, err
	}
	return h, nil
}

func readExact(h syscall.Handle, dst []byte) bool {
	for total := 0; total < len(dst); {
		var got uint32
		if err := syscall.ReadFile(h, dst[total:], &got, nil); err != nil || got == 0 {
			return false
		}
		total += int(got)
	}
	return true
}

func send(h syscall.Handle, id uint16, body string) bool {
	buf := frame(id, body)
	var wrote uint32
	err := syscall.WriteFile(h, buf, &wrote, nil)
	return err == nil && int(wrote) == len(buf)
}

func serve(h syscall.Handle) {
	for {
		var hdr [4]byte
		if !readExact(h, hdr[:]) {
			return
		}
		total := int(hdr[0]) | int(hdr[1])<<8
		id := uint16(hdr[2]) | uint16(hdr[3])<<8
		if total < 4 {
			return
		}
		payload := make([]byte, total-4)
		if !readExact(h, payload) {
			return
		}
		switch id {
		case 1000:
			pub, ok := findJSONString(payload, "publicKey")
			if !ok {
				logf("handshake without a public key")
				return
			}
			var r [16]byte
			if _, err := rand.Read(r[:]); err != nil {
				return
			}
			key := hex.EncodeToString(r[:])
			v2000, err := value2000(pub, key)
			if err != nil {
				logf("handshake failed: %v", err)
				return
			}
			if !send(h, 2000, reply(v2000)) {
				return
			}
			time.Sleep(20 * time.Millisecond) // the official launcher waits ~20 ms
			v2001, err := value2001(key, session)
			if err != nil || !send(h, 2001, reply(v2001)) {
				return
			}
		case 1001:
			if !accepted.Swap(true) {
				logf("game accepted the session")
			}
		}
	}
}

func serverLoop(first syscall.Handle) {
	h := first
	for {
		if h == 0 {
			var err error
			if h, err = createPipe(); err != nil {
				time.Sleep(time.Second)
				continue
			}
		}
		r, _, err := procConnectNamedPipe.Call(uintptr(h), 0)
		if r == 0 && err != syscall.Errno(errorPipeConnected) {
			syscall.CloseHandle(h)
			h = 0
			continue
		}
		connected.Store(true)
		serve(h)
		procDisconnectPipe.Call(uintptr(h))
		syscall.CloseHandle(h)
		h = 0
	}
}

// ---- game process -----------------------------------------------------------

func startGame(exe, cwd string) (uint32, error) {
	exeW, _ := syscall.UTF16PtrFromString(exe)
	cwdW, _ := syscall.UTF16PtrFromString(cwd)
	cmdW, _ := syscall.UTF16FromString(`"` + exe + `"`)
	var si syscall.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi syscall.ProcessInformation
	if err := syscall.CreateProcess(exeW, &cmdW[0], nil, nil, false, 0, nil, cwdW, &si, &pi); err != nil {
		return 0, err
	}
	syscall.CloseHandle(pi.Thread)
	syscall.CloseHandle(pi.Process)
	return pi.ProcessId, nil
}

var wineSystem = map[string]bool{
	"explorer.exe": true, "tabtip.exe": true, "conhost.exe": true, "services.exe": true,
	"winedevice.exe": true, "plugplay.exe": true, "svchost.exe": true, "rpcss.exe": true,
	"xalia.exe": true, "winemenubuilder.exe": true, "wineboot.exe": true,
}

// waitForExit follows the game and every child it starts until all are gone for 3 s.
func waitForExit(pid uint32) {
	tracked := map[uint32]bool{pid: true}
	self := uint32(os.Getpid())
	gone := 0
	for gone < 3 {
		time.Sleep(time.Second)
		snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
		if err != nil {
			continue
		}
		type proc struct {
			pid, ppid uint32
			exe       string
		}
		var procs []proc
		var pe syscall.ProcessEntry32
		pe.Size = uint32(unsafe.Sizeof(pe))
		for err := syscall.Process32First(snap, &pe); err == nil; err = syscall.Process32Next(snap, &pe) {
			procs = append(procs, proc{pe.ProcessID, pe.ParentProcessID, syscall.UTF16ToString(pe.ExeFile[:])})
		}
		syscall.CloseHandle(snap)
		for grew := true; grew; {
			grew = false
			for _, p := range procs {
				if p.pid != self && !tracked[p.pid] && tracked[p.ppid] && len(tracked) < 512 &&
					!wineSystem[strings.ToLower(p.exe)] {
					tracked[p.pid] = true
					grew = true
				}
			}
		}
		alive := false
		for _, p := range procs {
			alive = alive || tracked[p.pid]
		}
		if alive {
			gone = 0
		} else {
			gone++
		}
	}
}

func main() {
	if len(os.Args) != 5 || os.Args[2] != "--launch" {
		fmt.Fprintln(os.Stderr, "usage: czn-stub.exe <session.json> --launch <game.exe> <cwd>")
		os.Exit(2)
	}
	// Read the session into memory and delete the file, so the token is not on disk
	// while the game runs.
	f, err := os.Open(os.Args[1])
	if err != nil {
		logf("cannot read the session file: %v", err)
		os.Exit(1)
	}
	session, err = io.ReadAll(io.LimitReader(f, maxSession+1))
	f.Close()
	os.Remove(os.Args[1])
	if err != nil || len(session) > maxSession {
		logf("bad session file")
		os.Exit(1)
	}
	defer wipe(session)

	// The pipe must exist before the game starts: the game gives up fast.
	first, err := createPipe()
	if err != nil {
		logf("cannot create the launcher pipe: %v", err)
		os.Exit(1)
	}
	pid, err := startGame(os.Args[3], os.Args[4])
	if err != nil {
		logf("cannot start %s: %v", os.Args[3], err)
		os.Exit(1)
	}
	logf("game started (pid %d)", pid)
	go serverLoop(first)
	waitForExit(pid)

	switch {
	case !connected.Load():
		logf("RESULT no-connect: the game never opened the launcher pipe (a game update may have changed it)")
		wipe(session)
		os.Exit(3)
	case !accepted.Load():
		logf("RESULT handshake-rejected: the game refused the session (token rejected, or the handshake changed)")
		wipe(session)
		os.Exit(4)
	}
	logf("RESULT ok")
}
