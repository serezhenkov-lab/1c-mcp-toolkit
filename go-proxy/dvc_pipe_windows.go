package main

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"toolkit-proxy/internal/rdpenv"
)

const dvcIPC = "MCPI\x01\x00\x00\x00"
const dvcIPCLink = "MCPI\x02\x00\x00\x00"

func dvcLogon(t windows.Token) (string, error) {
	groups, err := t.GetTokenGroups()
	if err != nil {
		return "", err
	}
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
			return g.Sid.String(), nil
		}
	}
	return "", windows.ERROR_ACCESS_DENIED
}

type dvcListener struct {
	name, owner, logon string
	client             func(string) bool
}

func newDVCListener() (*dvcListener, error) {
	t := windows.GetCurrentProcessToken()
	u, err := t.GetTokenUser()
	if err != nil {
		return nil, err
	}
	logon, err := dvcLogon(t)
	if err != nil {
		return nil, err
	}
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	return &dvcListener{
		name: rdpenv.PipePrefix + logon, owner: u.User.Sid.String(), logon: logon,
		client: func(path string) bool {
			if !strings.EqualFold(path, filepath.Join(dir, "mstsc.exe")) {
				return false
			}
			name, err := windows.UTF16PtrFromString(path)
			if err != nil {
				return false
			}
			file := windows.WinTrustFileInfo{Size: uint32(unsafe.Sizeof(windows.WinTrustFileInfo{})), FilePath: name}
			data := windows.WinTrustData{Size: uint32(unsafe.Sizeof(windows.WinTrustData{})), UIChoice: windows.WTD_UI_NONE,
				UnionChoice: windows.WTD_CHOICE_FILE, StateAction: windows.WTD_STATEACTION_VERIFY,
				ProvFlags: windows.WTD_CACHE_ONLY_URL_RETRIEVAL, FileOrCatalogOrBlobOrSgnrOrCert: unsafe.Pointer(&file)}
			err = windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, &data)
			data.StateAction = windows.WTD_STATEACTION_CLOSE
			windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, &data)
			return err == nil || verifyDVCCatalog(path)
		},
	}, nil
}

func (l *dvcListener) create(first bool) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(l.name)
	if err != nil {
		return 0, err
	}
	// The server needs FILE_CREATE_PIPE_INSTANCE. Limit the entire pipe to
	// this logon. Neither interactive users at large nor remote clients qualify.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + l.logon + ")")
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	mode := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		mode |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	return windows.CreateNamedPipe(name, mode, windows.PIPE_REJECT_REMOTE_CLIENTS, 33, 65536, 65536, 0, &sa)
}

func (l *dvcListener) verify(h windows.Handle) bool {
	var pid, session, ours uint32
	if windows.GetNamedPipeClientProcessId(h, &pid) != nil || pid == 0 ||
		windows.ProcessIdToSessionId(pid, &session) != nil || windows.ProcessIdToSessionId(uint32(os.Getpid()), &ours) != nil || session != ours {
		return false
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return false
	}
	defer token.Close()
	logon, err := dvcLogon(token)
	if err != nil || logon != l.logon {
		return false
	}
	u, err := token.GetTokenUser()
	if err != nil || u.User.Sid.String() != l.owner {
		return false
	}
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	return windows.QueryFullProcessImageName(process, 0, &buf[0], &n) == nil && l.client(windows.UTF16ToString(buf[:n]))
}

func waitDVC(ctx context.Context, h windows.Handle) error {
	e, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(e)
	ov := &windows.Overlapped{HEvent: e}
	err = windows.ConnectNamedPipe(h, ov)
	if err == windows.ERROR_PIPE_CONNECTED {
		return nil
	}
	if err != windows.ERROR_IO_PENDING {
		return err
	}
	stop := context.AfterFunc(ctx, func() { windows.CancelIoEx(h, ov) })
	var n uint32
	err = windows.GetOverlappedResult(h, ov, &n, true)
	stop()
	return err
}

// Keep one instance open across accepts so the name can never be taken
// between clients. Close the pending accept and every connection on shutdown.
func (l *dvcListener) serve(ctx context.Context, h windows.Handle, serve func(context.Context, dvcStream)) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	slots := make(chan struct{}, 32)
	for {
		if err := waitDVC(ctx, h); err != nil {
			windows.CloseHandle(h)
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		next, err := l.create(false)
		if err != nil {
			windows.CloseHandle(h)
			return err
		}
		select {
		case slots <- struct{}{}:
			wg.Add(1)
			go func(ctx context.Context, h windows.Handle) {
				defer wg.Done()
				defer func() { <-slots }()
				f := os.NewFile(uintptr(h), "toolkit-dvc")
				defer f.Close()
				// Give an established DVC time to send CLOSE and consume CLOSED.
				finished := make(chan struct{})
				defer close(finished)
				stop := context.AfterFunc(ctx, func() {
					select {
					case <-finished:
					case <-time.After(5 * time.Second):
						f.Close()
					}
				})
				defer stop()
				if f.SetDeadline(time.Now().Add(3*time.Second)) != nil {
					log.Print("DVC: IPC deadline unavailable")
					return
				}
				var hello [len(dvcIPC)]byte
				if _, err := io.ReadFull(f, hello[:]); err != nil || (string(hello[:]) != dvcIPC && string(hello[:]) != dvcIPCLink) {
					log.Print("DVC: IPC version or read failure")
					return
				}
				ok := false
				{
					conn, e := f.SyscallConn()
					if e != nil || conn.Control(func(raw uintptr) {
						handle := windows.Handle(raw)
						if callerSID(handle) != l.owner {
							log.Print("DVC: IPC owner mismatch")
							return
						}
						ok = l.verify(handle)
					}) != nil || !ok {
						log.Print("DVC: IPC client rejected")
						return
					}
				}
				if _, err := f.Write(hello[:]); err != nil {
					log.Print("DVC: IPC handshake write failed")
					return
				}
				if string(hello[:]) == dvcIPCLink {
					var tag pluginTag
					if _, err := io.ReadFull(f, tag[:]); err != nil {
						return
					}
					ctx = context.WithValue(ctx, pluginKey{}, tag)
				}
				serve(ctx, f)
			}(ctx, h)
		default:
			windows.CloseHandle(h)
		}
		h = next
	}
}
