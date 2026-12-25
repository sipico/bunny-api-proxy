// Package scopedkeys keeps a set of scoped bunny.net API keys for tests in an
// encrypted file in the repository, and compares what the real API allows
// each key with what mockbunny allows it.
//
// bunny.net sends an e-mail for every key that is created, so the keys are
// made once and reused. The file is encrypted with the account's API key.
// Whoever has that key already controls the account, so the file gives them
// nothing extra.
package scopedkeys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	fileVersion = 1
	hkdfInfo    = "bunny-api-proxy scoped test keys v1"
)

// ErrCannotOpen means that the file was sealed with another account key, or
// was changed.
var ErrCannotOpen = errors.New("the file with scoped test keys cannot be opened with this account key; " +
	"if the account key was replaced, run the workflow \"Create scoped test keys\" again")

// Key is one scoped key of the set.
type Key struct {
	Name        string   `json:"name"`
	Key         string   `json:"key"`
	Permissions []string `json:"permissions"`
	Scope       string   `json:"scope"`
}

// Zone is one of the two permanent test zones.
type Zone struct {
	ID     int64  `json:"id"`
	Domain string `json:"domain"`
}

// Set is the secret content of the file.
type Set struct {
	ZoneA Zone  `json:"zone_a"`
	ZoneB Zone  `json:"zone_b"`
	Keys  []Key `json:"keys"`
}

// Header is the readable part of the file. It cannot be changed without
// making the file unreadable.
type Header struct {
	Version int       `json:"version"`
	Batch   string    `json:"batch"` // part of the key names at bunny.net
	Expires time.Time `json:"expires"`
}

type sealedFile struct {
	Header
	Salt  []byte `json:"salt"`
	Nonce []byte `json:"nonce"`
	Data  []byte `json:"data"`
}

func newAEAD(accountKey string, salt []byte) (cipher.AEAD, error) {
	if accountKey == "" {
		return nil, errors.New("no account key")
	}
	key, err := hkdf.Key(sha256.New, []byte(accountKey), salt, hkdfInfo, 32)
	if err != nil { // coverage-ignore: only for impossible key lengths
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil { // coverage-ignore: the key is always 32 bytes
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts the set with a key derived from the account key.
func Seal(accountKey string, header Header, set *Set) ([]byte, error) {
	header.Version = fileVersion
	f := sealedFile{Header: header, Salt: make([]byte, 32), Nonce: make([]byte, 12)}
	_, _ = rand.Read(f.Salt)  // never fails
	_, _ = rand.Read(f.Nonce) // never fails
	aead, err := newAEAD(accountKey, f.Salt)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(set)
	if err != nil { // coverage-ignore: plain structs
		return nil, err
	}
	aad, err := json.Marshal(header)
	if err != nil { // coverage-ignore: fails only for years after 9999
		return nil, err
	}
	f.Data = aead.Seal(nil, f.Nonce, plain, aad)
	out, err := json.MarshalIndent(f, "", "  ")
	return append(out, '\n'), err
}

// ReadHeader returns the readable part of a sealed file.
func ReadHeader(sealed []byte) (Header, error) {
	var f sealedFile
	if err := json.Unmarshal(sealed, &f); err != nil {
		return Header{}, fmt.Errorf("not a file with scoped test keys: %w", err)
	}
	return f.Header, nil
}

// Open decrypts a sealed file.
func Open(accountKey string, sealed []byte) (Header, *Set, error) {
	var f sealedFile
	if err := json.Unmarshal(sealed, &f); err != nil {
		return Header{}, nil, fmt.Errorf("not a file with scoped test keys: %w", err)
	}
	if f.Version != fileVersion {
		return Header{}, nil, fmt.Errorf("unknown file version %d", f.Version)
	}
	aead, err := newAEAD(accountKey, f.Salt)
	if err != nil {
		return Header{}, nil, err
	}
	aad, err := json.Marshal(f.Header)
	if err != nil { // coverage-ignore: the header was just parsed
		return Header{}, nil, err
	}
	if len(f.Nonce) != aead.NonceSize() {
		return Header{}, nil, ErrCannotOpen
	}
	plain, err := aead.Open(nil, f.Nonce, f.Data, aad)
	if err != nil {
		return Header{}, nil, ErrCannotOpen
	}
	var set Set
	if err := json.Unmarshal(plain, &set); err != nil { // coverage-ignore: authenticated content written by Seal
		return Header{}, nil, err
	}
	return f.Header, &set, nil
}

// OpenFile reads and decrypts a sealed file.
func OpenFile(accountKey, path string) (Header, *Set, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path comes from the command line
	if err != nil {
		return Header{}, nil, err
	}
	return Open(accountKey, b)
}

// Get returns the key with this name.
func (s *Set) Get(name string) (string, error) {
	for _, k := range s.Keys {
		if k.Name == name {
			return k.Key, nil
		}
	}
	return "", fmt.Errorf("there is no scoped test key named %q", name)
}
