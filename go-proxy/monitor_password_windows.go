package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/crypto/argon2"
	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

const maxMonitorPassword = 1024

// Accept only the parameters we generate. Config values cannot increase the cost.
const monitorHashPrefix = "$argon2id$v=19$m=19456,t=2,p=1$"

type monitorPassword struct {
	salt, hash []byte
}

func monitorKey(password, salt []byte) []byte {
	return argon2.IDKey(password, salt, 2, 19*1024, 1, 32)
}

func hashMonitorPassword(password []byte) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	encode := base64.RawStdEncoding.EncodeToString
	return monitorHashPrefix + encode(salt) + "$" + encode(monitorKey(password, salt))
}

func parseMonitorPassword(s string) *monitorPassword {
	rest, ok := strings.CutPrefix(s, monitorHashPrefix)
	if !ok || len(rest) != 22+1+43 {
		return nil
	}
	a, b, ok := strings.Cut(rest, "$")
	if !ok {
		return nil
	}
	decode := base64.RawStdEncoding.Strict().DecodeString
	salt, err := decode(a)
	if err != nil || len(salt) != 16 {
		return nil
	}
	hash, err := decode(b)
	if err != nil || len(hash) != 32 {
		return nil
	}
	return &monitorPassword{salt: salt, hash: hash}
}

func (p *monitorPassword) matches(password []byte) bool {
	return subtle.ConstantTimeCompare(monitorKey(password, p.salt), p.hash) == 1
}

func setMonitorPassword(path string) error {
	read := func(prompt string) ([]byte, error) {
		fmt.Fprint(os.Stderr, prompt)
		data, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return data, err
	}
	password, err := read("Введите новый пароль монитора: ")
	defer clear(password)
	if err != nil {
		return err
	}
	if len(password) == 0 || len(password) > maxMonitorPassword || !utf8.Valid(password) {
		return errors.New("введите пароль от 1 до 1024 байт в UTF-8")
	}
	confirm, err := read("Повторите пароль: ")
	defer clear(confirm)
	if err != nil {
		return err
	}
	if !bytes.Equal(password, confirm) {
		return errors.New("пароли не совпадают")
	}
	if err = saveMonitorPassword(path, hashMonitorPassword(password)); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Пароль монитора включён. Перезапустите прокси для применения настроек.")
	return nil
}

// Preserve extension fields and exact numbers, including unknown nested settings.
func saveMonitorPassword(path, hash string) error {
	if err := plain(path, false); err != nil {
		return err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	bom := []byte{0xef, 0xbb, 0xbf}
	var cfg, monitor map[string]json.RawMessage
	if err = json.Unmarshal(bytes.TrimPrefix(raw, bom), &cfg); err != nil || cfg == nil {
		return errors.New("ожидается объект JSON в конфигурации")
	}
	if old := cfg["monitor"]; old != nil {
		if err = json.Unmarshal(old, &monitor); err != nil {
			return err
		}
	}
	if monitor == nil {
		monitor = make(map[string]json.RawMessage)
	}
	monitor["password_hash"], err = json.Marshal(hash)
	if err != nil {
		return err
	}
	monitor["use_password"] = json.RawMessage("true")
	cfg["monitor"], err = json.Marshal(monitor)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if bytes.HasPrefix(raw, bom) {
		data = append(bom, data...)
	}
	return replaceSettings(path, raw, append(data, '\n'))
}

func replaceSettings(path string, raw, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".monitor-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, raw) {
		return errors.New("конфигурация изменилась во время записи")
	}
	// ReplaceFileW preserves the original config's Windows DACL.
	dst, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	src, err := windows.UTF16PtrFromString(tmp.Name())
	if err != nil {
		return err
	}
	replace := windows.NewLazySystemDLL("kernel32.dll").NewProc("ReplaceFileW")
	ok, _, err := replace.Call(uintptr(unsafe.Pointer(dst)), uintptr(unsafe.Pointer(src)), 0, 0, 0, 0)
	if ok == 0 {
		return err
	}
	return nil
}
