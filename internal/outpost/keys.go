package outpost

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Keys are the two keys an outpost makes on its machine at install: the
// outpost key, which signs its requests, and the network key: its identity at
// the relays and its WireGuard key, whose public half the server pins.
type Keys struct {
	Outpost ed25519.PrivateKey
	Network *ecdh.PrivateKey
}

// NewKeys makes both keys from crypto/rand.
func NewKeys() (*Keys, error) {
	_, op, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("make the outpost key: %w", err)
	}
	// An X25519 key is a WireGuard key: WireGuard clamps the scalar when it
	// uses it, as crypto/ecdh does.
	nk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("make the network key: %w", err)
	}
	return &Keys{Outpost: op, Network: nk}, nil
}

// PublicKey is the base64 public half of the outpost key, as the link sends it.
func (k *Keys) PublicKey() string {
	return base64.StdEncoding.EncodeToString(k.Outpost.Public().(ed25519.PublicKey))
}

// NetworkPublicKey is the base64 public half of the network key.
func (k *Keys) NetworkPublicKey() string {
	return base64.StdEncoding.EncodeToString(k.Network.PublicKey().Bytes())
}

type keyFile struct {
	V       int    `json:"v"`
	Outpost string `json:"outpost"`
	Network string `json:"network"`
}

// ErrKeyOtherMachine is what loading keys sealed under another machine id
// answers: a key file copied from another machine never opens here.
var ErrKeyOtherMachine = errors.New("the outpost's key file does not open on this machine: it was made on another machine, or this machine's id changed. Ask an Admin to link the outpost again, and install with the new code")

// SealKeys is the key file's bytes, sealed to machineID (seal_*.go).
func SealKeys(k *Keys, machineID string) ([]byte, error) {
	plain, err := json.Marshal(keyFile{
		V:       1,
		Outpost: base64.StdEncoding.EncodeToString(k.Outpost.Seed()),
		Network: base64.StdEncoding.EncodeToString(k.Network.Bytes()),
	})
	if err != nil {
		return nil, err
	}
	return seal(plain, machineID)
}

// OpenKeys reads sealed key bytes under machineID.
func OpenKeys(sealed []byte, machineID string) (*Keys, error) {
	plain, err := unseal(sealed, machineID)
	if err != nil {
		return nil, err
	}
	var f keyFile
	if err := json.Unmarshal(plain, &f); err != nil || f.V != 1 {
		return nil, fmt.Errorf("the outpost's key file is unreadable; install again with a new code")
	}
	seed, err1 := base64.StdEncoding.DecodeString(f.Outpost)
	nb, err2 := base64.StdEncoding.DecodeString(f.Network)
	if err1 != nil || err2 != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("the outpost's key file is unreadable; install again with a new code")
	}
	nk, err := ecdh.X25519().NewPrivateKey(nb)
	if err != nil {
		return nil, fmt.Errorf("the outpost's key file is unreadable; install again with a new code")
	}
	return &Keys{Outpost: ed25519.NewKeyFromSeed(seed), Network: nk}, nil
}

// LoadKeys reads the key file at path under the machine's id.
func LoadKeys(path, machineID string) (*Keys, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the outpost's key: %w", err)
	}
	return OpenKeys(b, machineID)
}

// fileOwner is a file's uid and gid; -1 keeps the writer's.
type fileOwner struct{ uid, gid int }

// writeFileAtomic writes b to path through a temporary file in the same
// directory, so a crash leaves the old file or the new one, never half. The
// temporary file gets owner (when not nil) before the rename, so nothing
// changes the owner of a name the directory's owner could have replaced with
// a link.
func writeFileAtomic(path string, b []byte, mode os.FileMode, owner *fileOwner) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(mode); err != nil && !isWindows {
		tmp.Close()
		return err
	}
	if owner != nil {
		if err := tmp.Chown(owner.uid, owner.gid); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
