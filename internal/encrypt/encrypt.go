// Package encrypt is the optional encryption at rest, for the journal and
// exported archives.
//
// AES-256-GCM. The key is a secret the user keeps: 64 hex characters used as
// they are, or any other text taken as a passphrase and stretched with
// scrypt. Nothing here encrypts the vector store itself; that is a job for
// the disk. The formats are those of the Python implementation, so either
// reads what the other wrote.
package encrypt

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

const (
	KeyEnv     = "AI_HOUKAI_KEY"
	KeyFileEnv = "AI_HOUKAI_KEY_FILE"
	// Keycheck is the record beside the journal that says it is encrypted,
	// and lets a key be checked against it. It never holds the key.
	Keycheck = "keycheck.json"
	// ArchiveMagic starts every encrypted archive.
	ArchiveMagic = "AHKAIENC1\n"

	chunk    = 1 << 20
	nonceLen = 12
	tagLen   = 16
	saltLen  = 16
	// A passphrase is stretched with scrypt at these costs.
	scryptN, scryptR, scryptP = 1 << 14, 8, 1
)

var (
	rawKey = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	known  = []byte("ai-houkai key check")
)

// ErrEncryption matches every error of this package: encryption was asked
// for and cannot be done, or what is on disk is encrypted and cannot be read.
var ErrEncryption = errors.New("encryption error")

// ErrKey matches those among them that are about the key: none was given for
// something encrypted, or it is not the one it was encrypted with.
var ErrKey = errors.New("encryption key error")

type failure struct {
	msg string
	key bool
}

func (f *failure) Error() string { return f.msg }

func (f *failure) Is(target error) bool {
	return target == ErrEncryption || (f.key && target == ErrKey)
}

// Errorf is an error that matches ErrEncryption.
func Errorf(format string, args ...any) error {
	return &failure{msg: fmt.Sprintf(format, args...)}
}

// KeyErrorf is an error that matches ErrKey (and ErrEncryption).
func KeyErrorf(format string, args ...any) error {
	return &failure{msg: fmt.Sprintf(format, args...), key: true}
}

// GenerateKey is a new random key, as the 64 hex characters to keep.
func GenerateKey() string {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err) // the system has no randomness to give
	}
	return hex.EncodeToString(key)
}

// ReadKeyFile is the key on the first line of path.
func ReadKeyFile(path string) (string, error) {
	data, err := os.ReadFile(sidecar.ExpandUser(path))
	if err != nil {
		return "", KeyErrorf("the key file cannot be read: %v", err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	key := strings.TrimSpace(line)
	if key == "" {
		return "", KeyErrorf("the key file %s is empty", path)
	}
	return key, nil
}

// ReadKey is the key a process was given: AI_HOUKAI_KEY, else the first line
// of the file AI_HOUKAI_KEY_FILE names, else of keyFile. "" for none.
func ReadKey(keyFile string) (string, error) {
	if key := strings.TrimSpace(os.Getenv(KeyEnv)); key != "" {
		return key, nil
	}
	if path := os.Getenv(KeyFileEnv); path != "" {
		keyFile = path
	}
	if keyFile == "" {
		return "", nil
	}
	return ReadKeyFile(keyFile)
}

// Cipher is one secret, and the keys made from it.
type Cipher struct {
	secret string
	raw    []byte // the key itself, when the secret is one; nil for a passphrase

	mu   sync.Mutex
	keys map[string][]byte
}

// NewCipher takes a generated key or a passphrase.
func NewCipher(secret string) (*Cipher, error) {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return nil, KeyErrorf("the encryption key must be a non-empty string")
	}
	c := &Cipher{secret: secret, keys: map[string][]byte{}}
	if rawKey.MatchString(secret) {
		c.raw, _ = hex.DecodeString(secret)
	}
	return c, nil
}

// key is the 32-byte key for salt. A passphrase is stretched once per salt.
func (c *Cipher) key(salt []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if key, ok := c.keys[string(salt)]; ok {
		return key, nil
	}
	var key []byte
	if c.raw != nil {
		mac := hmac.New(sha256.New, c.raw)
		mac.Write(salt)
		key = mac.Sum(nil)
	} else {
		var err error
		if key, err = scryptKey([]byte(c.secret), salt, scryptN, scryptR, scryptP, 32); err != nil {
			return nil, Errorf("the encryption key cannot be derived: %v", err)
		}
	}
	c.keys[string(salt)] = key
	return key, nil
}

func (c *Cipher) aead(salt []byte) (cipher.AEAD, error) {
	key, err := c.key(salt)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, Errorf("%v", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, Errorf("%v", err)
	}
	return aead, nil
}

// Bind is the key for salt, ready for use on many small values.
func (c *Cipher) Bind(salt []byte) (*Bound, error) {
	aead, err := c.aead(salt)
	if err != nil {
		return nil, err
	}
	return &Bound{aead: aead}, nil
}

// pieceNonce places a piece in its file: which one it is, and whether it is
// the last.
func pieceNonce(prefix []byte, index uint32, last bool) []byte {
	nonce := make([]byte, nonceLen)
	copy(nonce, prefix)
	binary.BigEndian.PutUint32(nonce[nonceLen-5:], index)
	if last {
		nonce[nonceLen-1] = 1
	}
	return nonce
}

// EncryptFile copies source to target in pieces, each sealed with its place
// in the file, so one cannot be dropped, repeated or moved unnoticed.
func (c *Cipher) EncryptFile(source io.Reader, target io.Writer) error {
	head := make([]byte, saltLen+nonceLen-5)
	if _, err := rand.Read(head); err != nil {
		return Errorf("%v", err)
	}
	salt, prefix := head[:saltLen], head[saltLen:]
	aead, err := c.aead(salt)
	if err != nil {
		return err
	}
	if _, err := target.Write(append([]byte(ArchiveMagic), head...)); err != nil {
		return err
	}
	read := func() ([]byte, error) {
		piece := make([]byte, chunk)
		n, err := io.ReadFull(source, piece)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			err = nil
		}
		return piece[:n], err
	}
	piece, err := read()
	if err != nil {
		return err
	}
	for index := uint32(0); ; index++ {
		following, err := read()
		if err != nil {
			return err
		}
		last := len(following) == 0
		sealed := aead.Seal(nil, pieceNonce(prefix, index, last), piece, []byte(ArchiveMagic))
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(sealed)))
		if _, err := target.Write(append(size[:], sealed...)); err != nil {
			return err
		}
		if last {
			return nil
		}
		piece = following
	}
}

// DecryptFile is the reverse. target gets nothing a wrong key or a damaged
// file produced: each piece is checked before it is written, and a file cut
// short is an error. name is what the errors call the file.
func (c *Cipher) DecryptFile(source io.Reader, target io.Writer, name string) error {
	head := make([]byte, len(ArchiveMagic)+saltLen+nonceLen-5)
	if _, err := io.ReadFull(source, head); err != nil || !bytes.HasPrefix(head, []byte(ArchiveMagic)) {
		return Errorf("%s: not an encrypted ai-houkai archive", name)
	}
	salt, prefix := head[len(ArchiveMagic):len(ArchiveMagic)+saltLen], head[len(ArchiveMagic)+saltLen:]
	aead, err := c.aead(salt)
	if err != nil {
		return err
	}
	for index := uint32(0); ; index++ {
		var size [4]byte
		if _, err := io.ReadFull(source, size[:]); err != nil {
			return Errorf("%s: the encrypted archive is cut short", name)
		}
		length := binary.BigEndian.Uint32(size[:])
		if length < tagLen || length > chunk+tagLen {
			return Errorf("%s: the encrypted archive is cut short or damaged", name)
		}
		sealed := make([]byte, length)
		if _, err := io.ReadFull(source, sealed); err != nil {
			return Errorf("%s: the encrypted archive is cut short or damaged", name)
		}
		piece, err := aead.Open(nil, pieceNonce(prefix, index, false), sealed, []byte(ArchiveMagic))
		last := false
		if err != nil {
			piece, err = aead.Open(nil, pieceNonce(prefix, index, true), sealed, []byte(ArchiveMagic))
			last = true
		}
		if err != nil {
			if index == 0 {
				return KeyErrorf("%s: the encryption key does not open this archive", name)
			}
			return Errorf("%s: the encrypted archive is damaged", name)
		}
		if _, err := target.Write(piece); err != nil {
			return err
		}
		if last {
			var more [1]byte
			if n, _ := source.Read(more[:]); n > 0 {
				return Errorf("%s: data after the end of the archive", name)
			}
			return nil
		}
	}
}

// Bound is a key ready for use on many small values.
type Bound struct{ aead cipher.AEAD }

// Seal is data sealed under a fresh nonce and bound to aad, as text.
func (b *Bound) Seal(data, aad []byte) string {
	nonce := make([]byte, nonceLen, nonceLen+len(data)+tagLen)
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b.aead.Seal(nonce, nonce, data, aad))
}

// Open is the value sealed in token; false if it was not sealed with this
// key and aad, or was altered since.
func (b *Bound) Open(token string, aad []byte) ([]byte, bool) {
	raw, err := base64.StdEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) < nonceLen+tagLen {
		return nil, false
	}
	data, err := b.aead.Open(nil, raw[:nonceLen], raw[nonceLen:], aad)
	if err != nil {
		return nil, false
	}
	if data == nil {
		data = []byte{}
	}
	return data, true
}

// IsEncryptedArchive says whether the file at path starts as one.
func IsEncryptedArchive(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, len(ArchiveMagic))
	_, err = io.ReadFull(f, head)
	return err == nil && string(head) == ArchiveMagic
}

// KeycheckPath is where the key record of the journal kept in dir is.
func KeycheckPath(dir string) string { return filepath.Join(dir, Keycheck) }

// OpenStoreCipher is the cipher for the journal kept in dir, checked against
// the record left there when encryption was first switched on; both are nil
// when there is no key and none is needed.
//
// It fails with an error matching ErrKey when the directory was encrypted
// and no key (secret ""), or another key, is given. Nothing is written in
// either case. The first use with a key writes the record, unless create is
// false.
func OpenStoreCipher(dir, secret string, create bool) (*Cipher, *Bound, error) {
	path := KeycheckPath(dir)
	raw, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, Errorf("%s: the key record cannot be read: %v", path, err)
	}
	if strings.TrimSpace(secret) == "" {
		if exists {
			return nil, nil, KeyErrorf("the journal in %s is encrypted and no key was given: set %s or %s",
				dir, KeyEnv, KeyFileEnv)
		}
		return nil, nil, nil
	}
	c, err := NewCipher(secret)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		salt := make([]byte, saltLen)
		if _, err := rand.Read(salt); err != nil {
			return nil, nil, Errorf("%v", err)
		}
		bound, err := c.Bind(salt)
		if err != nil {
			return nil, nil, err
		}
		if create {
			if err := sidecar.WriteJSON(path, map[string]any{
				"v": 1, "cipher": "AES-256-GCM",
				"salt":  base64.StdEncoding.EncodeToString(salt),
				"check": bound.Seal(known, []byte("keycheck")),
			}); err != nil {
				return nil, nil, Errorf("%s: the key record cannot be written: %v", path, err)
			}
		}
		return c, bound, nil
	}
	// A record that cannot be used is an error, never a reason to start over:
	// whatever was sealed with the key it stood for would be lost with it.
	var record struct {
		Salt  *string `json:"salt"`
		Check *string `json:"check"`
	}
	if json.Unmarshal(raw, &record) != nil || record.Salt == nil || record.Check == nil {
		return nil, nil, Errorf("%s: not a usable key record", path)
	}
	salt, err := base64.StdEncoding.Strict().DecodeString(*record.Salt)
	if err != nil {
		return nil, nil, Errorf("%s: not a usable key record", path)
	}
	bound, err := c.Bind(salt)
	if err != nil {
		return nil, nil, err
	}
	if value, ok := bound.Open(*record.Check, []byte("keycheck")); !ok || !bytes.Equal(value, known) {
		return nil, nil, KeyErrorf("the encryption key does not match the one %s was encrypted with", dir)
	}
	return c, bound, nil
}
