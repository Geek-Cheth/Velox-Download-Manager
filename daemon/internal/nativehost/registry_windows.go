//go:build windows

package nativehost

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	advapi32        = syscall.NewLazyDLL("advapi32.dll")
	regCreateKeyEx  = advapi32.NewProc("RegCreateKeyExW")
	regSetValueEx   = advapi32.NewProc("RegSetValueExW")
	regOpenKeyEx    = advapi32.NewProc("RegOpenKeyExW")
	regQueryValueEx = advapi32.NewProc("RegQueryValueExW")
	regDeleteKey    = advapi32.NewProc("RegDeleteKeyW")
	regCloseKey     = advapi32.NewProc("RegCloseKey")
)

type registryKey uintptr

const currentUser registryKey = syscall.HKEY_CURRENT_USER

// Registry APIs return an LSTATUS directly, independent of GetLastError.
func registryError(status uintptr) error {
	if status != 0 {
		return syscall.Errno(uint32(status))
	}
	return nil
}

func (root registryKey) open(path string) (registryKey, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var key registryKey
	status, _, _ := regOpenKeyEx.Call(uintptr(root), uintptr(unsafe.Pointer(name)), 0,
		syscall.KEY_READ, uintptr(unsafe.Pointer(&key)))
	return key, registryError(status)
}

func (root registryKey) create(path string, access uint32) (registryKey, error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var key registryKey
	status, _, _ := regCreateKeyEx.Call(uintptr(root), uintptr(unsafe.Pointer(name)), 0,
		0, 0, uintptr(access), 0, uintptr(unsafe.Pointer(&key)), 0)
	return key, registryError(status)
}

func (key registryKey) close() {
	regCloseKey.Call(uintptr(key))
}

func (root registryKey) delete(path string) error {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	status, _, _ := regDeleteKey.Call(uintptr(root), uintptr(unsafe.Pointer(name)))
	return registryError(status)
}

func (root registryKey) setDefault(path, value string) error {
	data, err := syscall.UTF16FromString(value)
	if err != nil {
		return err
	}
	key, err := root.create(path, syscall.KEY_SET_VALUE)
	if err != nil {
		return err
	}
	defer key.close()
	status, _, _ := regSetValueEx.Call(uintptr(key), 0, 0, syscall.REG_SZ,
		uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)*2))
	return registryError(status)
}

func (key registryKey) readDefault() (string, error) {
	var kind, size uint32
	status, _, _ := regQueryValueEx.Call(uintptr(key), 0, 0, uintptr(unsafe.Pointer(&kind)),
		0, uintptr(unsafe.Pointer(&size)))
	if err := registryError(status); err != nil {
		return "", fmt.Errorf("read registry default value: %w", err)
	}
	// A Windows manifest path fits in 32767 UTF-16 units plus a terminator.
	if kind != syscall.REG_SZ || size == 0 || size%2 != 0 || size > 65536 {
		return "", fmt.Errorf("invalid registry path (type %d, size %d)", kind, size)
	}
	data := make([]uint16, size/2)
	status, _, _ = regQueryValueEx.Call(uintptr(key), 0, 0, uintptr(unsafe.Pointer(&kind)),
		uintptr(unsafe.Pointer(&data[0])), uintptr(unsafe.Pointer(&size)))
	if err := registryError(status); err != nil {
		return "", fmt.Errorf("read registry default value: %w", err)
	}
	if kind != syscall.REG_SZ || size%2 != 0 {
		return "", fmt.Errorf("registry default value changed while reading")
	}
	return syscall.UTF16ToString(data[:size/2]), nil
}
