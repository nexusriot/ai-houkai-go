package encrypt

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var testKey = GenerateKey()

func mustCipher(t *testing.T, secret string) *Cipher {
	t.Helper()
	c, err := NewCipher(secret)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func random(t *testing.T, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	return data
}

func sealedFile(t *testing.T, c *Cipher, data []byte) []byte {
	t.Helper()
	var sealed bytes.Buffer
	if err := c.EncryptFile(bytes.NewReader(data), &sealed); err != nil {
		t.Fatal(err)
	}
	return sealed.Bytes()
}

func TestAKeyIs64HexCharactersAndNewEachTime(t *testing.T) {
	if raw, err := hex.DecodeString(testKey); err != nil || len(raw) != 32 || GenerateKey() == GenerateKey() {
		t.Fatal(testKey, err)
	}
}

func TestAFileComesBackAsItWas(t *testing.T) {
	for _, size := range []int{0, 1, 1000, 1<<20 - 1, 1 << 20, 1<<20 + 1, 2<<20 + 17} {
		data := random(t, size)
		sealed := sealedFile(t, mustCipher(t, testKey), data)
		if !bytes.HasPrefix(sealed, []byte(ArchiveMagic)) {
			t.Fatalf("%d: no magic", size)
		}
		if size >= 64 && bytes.Contains(sealed, data[:64]) {
			t.Fatalf("%d: the start of the file is readable", size)
		}
		var back bytes.Buffer
		if err := mustCipher(t, testKey).DecryptFile(bytes.NewReader(sealed), &back, "archive"); err != nil {
			t.Fatalf("%d: %v", size, err)
		}
		if !bytes.Equal(back.Bytes(), data) {
			t.Fatalf("%d: came back different", size)
		}
	}
}

func TestAnotherKeyOpensNothing(t *testing.T) {
	sealed := sealedFile(t, mustCipher(t, testKey), bytes.Repeat([]byte("x"), 5000))
	var back bytes.Buffer
	err := mustCipher(t, GenerateKey()).DecryptFile(bytes.NewReader(sealed), &back, "archive")
	if !errors.Is(err, ErrKey) || !errors.Is(err, ErrEncryption) || !strings.Contains(err.Error(), "does not open") {
		t.Fatal(err)
	}
	if back.Len() != 0 {
		t.Fatal("something was written")
	}
}

func TestADamagedFileIsRefused(t *testing.T) {
	sealed := sealedFile(t, mustCipher(t, testKey), random(t, 2<<20+5))
	piece := 1<<20 + 16 + 4
	head := len(ArchiveMagic) + 16 + 7
	for damage, change := range map[string]func([]byte) []byte{
		"cut":   func(raw []byte) []byte { return raw[:len(raw)-10] },
		"flip":  func(raw []byte) []byte { raw[head+piece+100] ^= 1; return raw },
		"extra": func(raw []byte) []byte { return append(raw, "more"...) },
		"swap": func(raw []byte) []byte {
			first := append([]byte{}, raw[head:head+piece]...)
			copy(raw[head:], raw[head+piece:head+2*piece])
			copy(raw[head+piece:], first)
			return raw
		},
		"drop_last": func(raw []byte) []byte { return raw[:head+2*piece] },
	} {
		raw := change(append([]byte{}, sealed...))
		err := mustCipher(t, testKey).DecryptFile(bytes.NewReader(raw), &bytes.Buffer{}, "archive")
		if !errors.Is(err, ErrEncryption) {
			t.Errorf("%s: %v", damage, err)
		}
		// A first piece that does not open is all a wrong key shows, too.
		if errors.Is(err, ErrKey) != (damage == "swap") {
			t.Errorf("%s: a wrong key or not: %v", damage, err)
		}
	}
}

func TestNotAnArchive(t *testing.T) {
	err := mustCipher(t, testKey).DecryptFile(strings.NewReader("plain text"), &bytes.Buffer{}, "archive")
	if !errors.Is(err, ErrEncryption) || !strings.Contains(err.Error(), "not an encrypted") {
		t.Fatal(err)
	}
}

func TestAPassphraseWorksAsAKey(t *testing.T) {
	sealed := sealedFile(t, mustCipher(t, "correct horse battery staple"), []byte("hello"))
	var back bytes.Buffer
	if err := mustCipher(t, "correct horse battery staple").DecryptFile(bytes.NewReader(sealed), &back, "a"); err != nil || back.String() != "hello" {
		t.Fatal(back.String(), err)
	}
	err := mustCipher(t, "correct horse battery stapler").DecryptFile(bytes.NewReader(sealed), &bytes.Buffer{}, "a")
	if !errors.Is(err, ErrKey) {
		t.Fatal(err)
	}
}

// What hashlib.scrypt(n=1<<14, r=8, p=1, dklen=32) gives for the same input:
// a passphrase opens here what it sealed there.
func TestAPassphraseIsStretchedAsThePythonPortDoes(t *testing.T) {
	salt := make([]byte, 16)
	for i := range salt {
		salt[i] = byte(i)
	}
	key, err := mustCipher(t, "correct horse battery staple").key(salt)
	if err != nil || hex.EncodeToString(key) != "d7590aca2c9801cf06eeba772a69dc31ce3862591d96522ac4e6bba6ad1f31a5" {
		t.Fatalf("%x %v", key, err)
	}
}

func TestAnEmptyKeyIsRefused(t *testing.T) {
	for _, bad := range []string{"", "   "} {
		if _, err := NewCipher(bad); !errors.Is(err, ErrKey) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestSmallValuesAreBoundToWhatTheyBelongTo(t *testing.T) {
	bound, err := mustCipher(t, testKey).Bind([]byte("salt"))
	if err != nil {
		t.Fatal(err)
	}
	token := bound.Seal([]byte("value"), []byte("j7"))
	if got, ok := bound.Open(token, []byte("j7")); !ok || string(got) != "value" {
		t.Fatal(got, ok)
	}
	other, _ := mustCipher(t, GenerateKey()).Bind([]byte("salt"))
	for what, opened := range map[string]func() ([]byte, bool){
		"another aad": func() ([]byte, bool) { return bound.Open(token, []byte("j8")) },
		"altered":     func() ([]byte, bool) { return bound.Open(token[:len(token)-4]+"AAAA", []byte("j7")) },
		"not base64":  func() ([]byte, bool) { return bound.Open("not base64 !!", []byte("j7")) },
		"too short":   func() ([]byte, bool) { return bound.Open("AAAA", []byte("j7")) },
		"another key": func() ([]byte, bool) { return other.Open(token, []byte("j7")) },
		"another salt": func() ([]byte, bool) {
			b, _ := mustCipher(t, testKey).Bind([]byte("pepper"))
			return b.Open(token, []byte("j7"))
		},
	} {
		if got, ok := opened(); ok {
			t.Errorf("%s opens: %q", what, got)
		}
	}
	if bound.Seal([]byte("value"), []byte("j7")) == token {
		t.Error("the nonce was used twice")
	}
}

func TestWhereTheKeyIsReadFrom(t *testing.T) {
	t.Setenv(KeyEnv, "")
	t.Setenv(KeyFileEnv, "")
	if key, err := ReadKey(""); key != "" || err != nil {
		t.Fatal(key, err)
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "key")
	if err := os.WriteFile(file, []byte("  "+testKey+"  \nsecond line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := ReadKey(file); key != testKey || err != nil {
		t.Fatal(key, err)
	}
	t.Setenv(KeyFileEnv, file)
	if key, err := ReadKey(""); key != testKey || err != nil {
		t.Fatal(key, err)
	}
	t.Setenv(KeyEnv, "from the environment")
	if key, err := ReadKey(""); key != "from the environment" || err != nil {
		t.Fatal(key, err)
	}
	t.Setenv(KeyEnv, "")
	t.Setenv(KeyFileEnv, filepath.Join(dir, "missing"))
	if _, err := ReadKey(""); !errors.Is(err, ErrKey) || !strings.Contains(err.Error(), "cannot be read") {
		t.Fatal(err)
	}
	t.Setenv(KeyFileEnv, "")
	if err := os.WriteFile(filepath.Join(dir, "empty"), []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKey(filepath.Join(dir, "empty")); !errors.Is(err, ErrKey) || !strings.Contains(err.Error(), "empty") {
		t.Fatal(err)
	}
}

func TestTheKeyRecord(t *testing.T) {
	dir := t.TempDir()
	if c, b, err := OpenStoreCipher(dir, "", true); c != nil || b != nil || err != nil {
		t.Fatal(c, b, err)
	}
	if _, _, err := OpenStoreCipher(dir, testKey, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(KeycheckPath(dir)); err == nil {
		t.Fatal("a record was written though none was to be")
	}
	_, first, err := OpenStoreCipher(dir, testKey, true)
	if err != nil {
		t.Fatal(err)
	}
	record, _ := os.ReadFile(KeycheckPath(dir))
	if bytes.Contains(record, []byte(testKey)) || !bytes.Contains(record, []byte(`"AES-256-GCM"`)) {
		t.Fatalf("%s", record)
	}
	_, again, err := OpenStoreCipher(dir, testKey, true)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := again.Open(first.Seal([]byte("v"), nil), nil); !ok || string(got) != "v" {
		t.Fatal("the second opening has another key")
	}
	if _, _, err := OpenStoreCipher(dir, "", true); !errors.Is(err, ErrKey) || !strings.Contains(err.Error(), "no key was given") {
		t.Fatal(err)
	}
	if _, _, err := OpenStoreCipher(dir, "another key entirely", true); !errors.Is(err, ErrKey) || !strings.Contains(err.Error(), "does not match") {
		t.Fatal(err)
	}
	for _, damaged := range []string{`{"v": 1}`, `not json`, `{"salt": "!!", "check": "x"}`} {
		if err := os.WriteFile(KeycheckPath(dir), []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, err := OpenStoreCipher(dir, testKey, true)
		if !errors.Is(err, ErrEncryption) || errors.Is(err, ErrKey) || !strings.Contains(err.Error(), "not a usable key record") {
			t.Errorf("%s: %v", damaged, err)
		}
		if now, _ := os.ReadFile(KeycheckPath(dir)); string(now) != damaged {
			t.Errorf("%s was replaced", damaged)
		}
	}
}

func TestIsEncryptedArchive(t *testing.T) {
	dir := t.TempDir()
	sealed, plain := filepath.Join(dir, "sealed"), filepath.Join(dir, "plain")
	_ = os.WriteFile(sealed, sealedFile(t, mustCipher(t, testKey), []byte("x")), 0o600)
	_ = os.WriteFile(plain, []byte("AHKAI"), 0o600)
	if !IsEncryptedArchive(sealed) || IsEncryptedArchive(plain) || IsEncryptedArchive(filepath.Join(dir, "none")) {
		t.Fatal("told apart wrongly")
	}
}
