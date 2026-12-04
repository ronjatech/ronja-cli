package outpost

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

// seal protects the key file with DPAPI at machine scope, with the machine id
// as entropy: a copied file opens on no other machine, and the data
// directory's ACL keeps it from every account but the service's and
// Administrators'.
func seal(plain []byte, machineID string) ([]byte, error) {
	if machineID == "" {
		return nil, errors.New("this machine has no id to seal the outpost's key to")
	}
	in := blob(plain)
	ent := blob([]byte(machineID))
	var out windows.DataBlob
	desc, _ := windows.UTF16PtrFromString("Ronja Outpost key")
	if err := windows.CryptProtectData(&in, desc, &ent, 0, nil, windows.CRYPTPROTECT_LOCAL_MACHINE|windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return append([]byte{}, unsafe.Slice(out.Data, out.Size)...), nil
}

func unseal(sealed []byte, machineID string) ([]byte, error) {
	if len(sealed) == 0 {
		return nil, errors.New("the outpost's key file is unreadable; install again with a new code")
	}
	in := blob(sealed)
	ent := blob([]byte(machineID))
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(&in, nil, &ent, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, ErrKeyOtherMachine
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return append([]byte{}, unsafe.Slice(out.Data, out.Size)...), nil
}

func blob(b []byte) windows.DataBlob {
	if len(b) == 0 {
		return windows.DataBlob{}
	}
	return windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
}
