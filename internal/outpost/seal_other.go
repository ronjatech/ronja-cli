//go:build !windows

package outpost

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"errors"
)

var sealMagic = []byte("ROS1")

// seal binds the key file to the machine: AES-GCM under a key derived from
// the machine id, which is read from the OS and never stored with it. The id
// is not a secret; the file's mode (0600, the service user's) keeps the keys
// from other users, and the binding makes a copied file refuse to open on
// another machine instead of reporting from it.
func seal(plain []byte, machineID string) ([]byte, error) {
	aead, err := sealAEAD(machineID)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{}, sealMagic...)
	out = append(out, nonce...)
	return aead.Seal(out, nonce, plain, sealMagic), nil
}

func unseal(sealed []byte, machineID string) ([]byte, error) {
	aead, err := sealAEAD(machineID)
	if err != nil {
		return nil, err
	}
	n := len(sealMagic) + aead.NonceSize()
	if len(sealed) < n || string(sealed[:len(sealMagic)]) != string(sealMagic) {
		return nil, errors.New("the outpost's key file is unreadable; install again with a new code")
	}
	plain, err := aead.Open(nil, sealed[len(sealMagic):n], sealed[n:], sealMagic)
	if err != nil {
		return nil, ErrKeyOtherMachine
	}
	return plain, nil
}

func sealAEAD(machineID string) (cipher.AEAD, error) {
	if machineID == "" {
		return nil, errors.New("this machine has no id to seal the outpost's key to")
	}
	k := sha256.Sum256([]byte("ronja-outpost-seal-v1\n" + machineID))
	block, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
