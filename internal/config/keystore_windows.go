//go:build windows

package config

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	credTypeGeneric         = 1
	credPersistLocalMachine = 2
	maxWinCredBlobBytes     = 2560 // CRED_MAX_CREDENTIAL_BLOB_SIZE (5 * 512)
	winErrNotFound          = windows.Errno(1168)
)

var (
	modAdvapi32   = windows.NewLazySystemDLL("advapi32.dll")
	procCredRead  = modAdvapi32.NewProc("CredReadW")
	procCredWrite = modAdvapi32.NewProc("CredWriteW")
	procCredDel   = modAdvapi32.NewProc("CredDeleteW")
	procCredFree  = modAdvapi32.NewProc("CredFree")
)

type winCredential struct {
	Flags              uint32
	Type               uint32
	TargetName         *uint16
	Comment            *uint16
	LastWritten        windows.Filetime
	CredentialBlobSize uint32
	CredentialBlob     *byte
	Persist            uint32
	AttributeCount     uint32
	Attributes         uintptr
	TargetAlias        *uint16
	UserName           *uint16
}

type windowsKeystore struct{}

func newOSKeystore() secretStore { return windowsKeystore{} }

func (windowsKeystore) Name() string { return "Windows Credential Manager" }

func (windowsKeystore) Available() bool {
	if procCredRead.Find() != nil || procCredWrite.Find() != nil || procCredDel.Find() != nil || procCredFree.Find() != nil {
		return false
	}
	// Probe Credential Manager in this logon session so headless/SSH/container
	// sessions without a logon credential store cleanly report unavailable.
	targetPtr, err := windows.UTF16PtrFromString(winTarget("__probe__"))
	if err != nil {
		return false
	}
	var credPtr *winCredential
	r1, _, callErr := procCredRead.Call(
		uintptr(unsafe.Pointer(targetPtr)),
		uintptr(credTypeGeneric),
		0,
		uintptr(unsafe.Pointer(&credPtr)),
	)
	runtime.KeepAlive(targetPtr)
	if r1 != 0 {
		if credPtr != nil {
			procCredFree.Call(uintptr(unsafe.Pointer(credPtr)))
		}
		return true
	}
	if callErr == winErrNotFound {
		return true
	}
	return false
}

func winTarget(account string) string {
	return keychainService + ":" + account
}

func (windowsKeystore) Get(account string) (string, error) {
	if err := validateKeychainAccount(account); err != nil {
		return "", err
	}
	targetPtr, err := windows.UTF16PtrFromString(winTarget(account))
	if err != nil {
		return "", err
	}
	var credPtr *winCredential
	r1, _, callErr := procCredRead.Call(
		uintptr(unsafe.Pointer(targetPtr)),
		uintptr(credTypeGeneric),
		0,
		uintptr(unsafe.Pointer(&credPtr)),
	)
	runtime.KeepAlive(targetPtr)
	if r1 == 0 {
		if callErr == winErrNotFound {
			return "", nil
		}
		return "", fmt.Errorf("Windows Credential Manager read failed: %w", callErr)
	}
	if credPtr == nil {
		return "", nil
	}
	defer procCredFree.Call(uintptr(unsafe.Pointer(credPtr)))

	if credPtr.CredentialBlob == nil || credPtr.CredentialBlobSize == 0 {
		return "", nil
	}
	blob := unsafe.Slice(credPtr.CredentialBlob, credPtr.CredentialBlobSize)
	return string(blob), nil
}

func (windowsKeystore) Set(account, secret string) error {
	if err := validateKeychainAccount(account); err != nil {
		return err
	}
	blob := []byte(secret)
	if len(blob) > maxWinCredBlobBytes {
		return fmt.Errorf("API key exceeds Windows Credential Manager limit (%d bytes)", maxWinCredBlobBytes)
	}
	targetPtr, err := windows.UTF16PtrFromString(winTarget(account))
	if err != nil {
		return err
	}
	userPtr, err := windows.UTF16PtrFromString(account)
	if err != nil {
		return err
	}
	var blobPtr *byte
	if len(blob) > 0 {
		blobPtr = &blob[0]
	}
	cred := winCredential{
		Type:               credTypeGeneric,
		TargetName:         targetPtr,
		CredentialBlobSize: uint32(len(blob)),
		CredentialBlob:     blobPtr,
		Persist:            credPersistLocalMachine,
		UserName:           userPtr,
	}
	r1, _, callErr := procCredWrite.Call(uintptr(unsafe.Pointer(&cred)), 0)
	runtime.KeepAlive(&cred)
	runtime.KeepAlive(blob)
	runtime.KeepAlive(targetPtr)
	runtime.KeepAlive(userPtr)
	if r1 == 0 {
		return fmt.Errorf("Windows Credential Manager write failed: %w", callErr)
	}
	return nil
}

func (windowsKeystore) Delete(account string) error {
	if err := validateKeychainAccount(account); err != nil {
		return err
	}
	targetPtr, err := windows.UTF16PtrFromString(winTarget(account))
	if err != nil {
		return err
	}
	r1, _, callErr := procCredDel.Call(
		uintptr(unsafe.Pointer(targetPtr)),
		uintptr(credTypeGeneric),
		0,
	)
	runtime.KeepAlive(targetPtr)
	if r1 == 0 && callErr != winErrNotFound {
		return fmt.Errorf("Windows Credential Manager delete failed: %w", callErr)
	}
	return nil
}
