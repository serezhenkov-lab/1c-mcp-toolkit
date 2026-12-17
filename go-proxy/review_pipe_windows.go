package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func reviewPipe() (windows.Handle, string, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, "", err
	}
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + sid + ")")
	if err != nil {
		return 0, "", err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	name, err := windows.UTF16PtrFromString(fmt.Sprintf(`\\.\pipe\toolkit-review-%d`, os.Getpid()))
	if err != nil {
		return 0, "", err
	}
	h, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_MESSAGE|windows.PIPE_READMODE_MESSAGE|windows.PIPE_REJECT_REMOTE_CLIENTS|windows.PIPE_NOWAIT, 1, 4096, 4096, 0, &sa)
	return h, sid, err
}

// Identify the effective token of the last message. Never perform disk or
// journal operations as the pipe client.
func callerSID(h windows.Handle) string {
	runtime.LockOSThread()
	proc := windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")
	ok, _, _ := proc.Call(uintptr(h))
	if ok == 0 {
		runtime.UnlockOSThread()
		return ""
	}
	var token windows.Token
	err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &token)
	if windows.RevertToSelf() != nil {
		os.Exit(1)
	}
	runtime.UnlockOSThread()
	if err != nil {
		return ""
	}
	defer token.Close()
	u, err := token.GetTokenUser()
	if err != nil {
		return ""
	}
	return u.User.Sid.String()
}

func readReview(ctx context.Context, h windows.Handle) []byte {
	var buf [2048]byte
	for end := time.Now().Add(3 * time.Second); ctx.Err() == nil && time.Now().Before(end); {
		var n uint32
		err := windows.ReadFile(h, buf[:], &n, nil)
		if err == nil && n > 0 {
			return buf[:n]
		}
		if err != nil && !errors.Is(err, windows.ERROR_NO_DATA) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	return nil
}

func reviewMessage(data []byte, actor, owner string, files map[string]*lane) string {
	if actor == "" || actor != owner {
		return "unauthorized"
	}
	var q reviewRequest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&q) != nil || dec.Decode(new(any)) != io.EOF {
		return "invalid_request"
	}
	l := files[q.Channel]
	if l == nil {
		return "invalid_channel"
	}
	return l.review(q, actor, owner)
}

func serveReviews(ctx context.Context, h windows.Handle, owner string, files map[string]*lane) {
	defer windows.CloseHandle(h)
	for ctx.Err() == nil {
		err := windows.ConnectNamedPipe(h, nil)
		if errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
			if data := readReview(ctx, h); data != nil {
				result := reviewMessage(data, callerSID(h), owner, files)
				var n uint32
				if windows.WriteFile(h, []byte(result), &n, nil) == nil {
					// Wait for the CLI to consume the reply before DisconnectNamedPipe.
					readReview(ctx, h)
				}
			}
			windows.DisconnectNamedPipe(h)
		} else if errors.Is(err, windows.ERROR_NO_DATA) {
			windows.DisconnectNamedPipe(h)
		} else if err != nil && !errors.Is(err, windows.ERROR_PIPE_LISTENING) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}
