//go:build windows

package main

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const (
	swShowNormal = 1
)

var (
	shell32DLL  = syscall.NewLazyDLL("shell32.dll")
	ole32DLL    = syscall.NewLazyDLL("ole32.dll")
	kernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	procShellExecuteW         = shell32DLL.NewProc("ShellExecuteW")
	procSHGetKnownFolderPath  = shell32DLL.NewProc("SHGetKnownFolderPath")
	procCoTaskMemFree         = ole32DLL.NewProc("CoTaskMemFree")
	procGetConsoleProcessList = kernel32DLL.NewProc("GetConsoleProcessList")
)

type windowsGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// FOLDERID_Downloads: {374DE290-123F-4565-9164-39C4925E467B}
var folderIDDownloads = windowsGUID{
	Data1: 0x374DE290,
	Data2: 0x123F,
	Data3: 0x4565,
	Data4: [8]byte{0x91, 0x64, 0x39, 0xC4, 0x92, 0x5E, 0x46, 0x7B},
}

func openBrowser(url string) {
	verbPtr, err := syscall.UTF16PtrFromString("open")
	if err != nil {
		log.Printf("openBrowser: invalid verb: %v", err)
		return
	}
	urlPtr, err := syscall.UTF16PtrFromString(url)
	if err != nil {
		log.Printf("openBrowser: invalid URL: %v", err)
		return
	}

	if err := procShellExecuteW.Find(); err == nil {
		ret, _, callErr := procShellExecuteW.Call(
			0,
			uintptr(unsafe.Pointer(verbPtr)),
			uintptr(unsafe.Pointer(urlPtr)),
			0,
			0,
			swShowNormal,
		)
		if ret > 32 {
			return
		}
		log.Printf("ShellExecuteW failed (code=%d): %v", ret, callErr)
	} else {
		log.Printf("ShellExecuteW unavailable: %v", err)
	}

	if !strings.ContainsAny(url, "&|<>^%\r\n") {
		cmd := exec.Command("cmd", "/c", "start", "", url)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if startErr := cmd.Start(); startErr == nil {
			go func() { _ = cmd.Wait() }()
		} else {
			log.Printf("cmd fallback failed: %v", startErr)
		}
	}
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	const maxLen = 32768
	n := 0
	for n < maxLen {
		ch := *(*uint16)(unsafe.Add(unsafe.Pointer(p), uintptr(n)*2))
		if ch == 0 {
			break
		}
		n++
	}
	return syscall.UTF16ToString(unsafe.Slice(p, n))
}

func defaultDownloadDir() string {
	if procSHGetKnownFolderPath.Find() == nil && procCoTaskMemFree.Find() == nil {
		var pathPtr *uint16
		hr, _, _ := procSHGetKnownFolderPath.Call(
			uintptr(unsafe.Pointer(&folderIDDownloads)),
			0,
			0,
			uintptr(unsafe.Pointer(&pathPtr)),
		)
		if pathPtr != nil {
			defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(pathPtr)))
		}
		if int32(hr) == 0 && pathPtr != nil {
			if dir := utf16PtrToString(pathPtr); dir != "" {
				return dir
			}
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Downloads")
}

func launchedByDoubleClick() bool {
	if len(os.Args) != 1 {
		return false
	}
	if err := procGetConsoleProcessList.Find(); err != nil {
		return false
	}
	var pids [2]uint32
	n, _, _ := procGetConsoleProcessList.Call(
		uintptr(unsafe.Pointer(&pids[0])),
		uintptr(len(pids)),
	)
	return n == 1
}
