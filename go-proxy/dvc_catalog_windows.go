package main

import (
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// System binaries such as mstsc.exe may be catalog-signed instead of
// containing an embedded signature. Verify membership and trust together.
func verifyDVCCatalog(path string) bool {
	dll := windows.NewLazySystemDLL("wintrust.dll")
	acquire := dll.NewProc("CryptCATAdminAcquireContext2")
	calc := dll.NewProc("CryptCATAdminCalcHashFromFileHandle2")
	if acquire.Find() != nil || calc.Find() != nil {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	alg, _ := windows.UTF16PtrFromString("SHA256")
	var admin uintptr
	ok, _, _ := acquire.Call(uintptr(unsafe.Pointer(&admin)), 0, uintptr(unsafe.Pointer(alg)), 0, 0)
	if ok == 0 {
		return false
	}
	defer dll.NewProc("CryptCATAdminReleaseContext").Call(admin, 0)
	var hash [32]byte
	n := uint32(len(hash))
	ok, _, _ = calc.Call(admin, f.Fd(), uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&hash[0])), 0)
	if ok == 0 || n != 32 {
		return false
	}
	cat, _, _ := dll.NewProc("CryptCATAdminEnumCatalogFromHash").Call(admin, uintptr(unsafe.Pointer(&hash[0])), uintptr(n), 0, 0)
	if cat == 0 {
		return false
	}
	defer dll.NewProc("CryptCATAdminReleaseCatalogContext").Call(admin, cat, 0)
	var info struct {
		size uint32
		path [windows.MAX_PATH]uint16
	}
	info.size = uint32(unsafe.Sizeof(info))
	ok, _, _ = dll.NewProc("CryptCATCatalogInfoFromContext").Call(cat, uintptr(unsafe.Pointer(&info)), 0)
	if ok == 0 {
		return false
	}
	// WINTRUST_CATALOG_INFO, wintrust.h
	var member struct {
		size, version      uint32
		catalog, tag, path *uint16
		file               uintptr
		digest             *byte
		length             uint32
		ctl, admin         uintptr
	}
	member.size = uint32(unsafe.Sizeof(member))
	member.catalog = &info.path[0]
	member.tag, _ = windows.UTF16PtrFromString(fmt.Sprintf("%X", hash))
	member.path, _ = windows.UTF16PtrFromString(path)
	member.file = f.Fd()
	member.digest = &hash[0]
	member.length = n
	member.admin = admin
	data := windows.WinTrustData{Size: uint32(unsafe.Sizeof(windows.WinTrustData{})), UIChoice: windows.WTD_UI_NONE,
		UnionChoice: windows.WTD_CHOICE_CATALOG, StateAction: windows.WTD_STATEACTION_VERIFY,
		ProvFlags: windows.WTD_CACHE_ONLY_URL_RETRIEVAL, FileOrCatalogOrBlobOrSgnrOrCert: unsafe.Pointer(&member)}
	err = windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, &data)
	data.StateAction = windows.WTD_STATEACTION_CLOSE
	windows.WinVerifyTrustEx(windows.InvalidHWND, &windows.WINTRUST_ACTION_GENERIC_VERIFY_V2, &data)
	runtime.KeepAlive(&member)
	return err == nil
}
