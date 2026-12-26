package encrypt

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/binary"
	"math/bits"
)

// scrypt is the key derivation function of RFC 7914, written out here
// because the standard library has PBKDF2 but not scrypt and this module
// takes no dependency for one function. scrypt_test.go checks it against the
// RFC's test vectors.
func scryptKey(password, salt []byte, n, r, p, keyLen int) ([]byte, error) {
	b, err := pbkdf2.Key(sha256.New, string(password), salt, 1, p*128*r)
	if err != nil {
		return nil, err
	}
	words := 32 * r // one block of 128*r bytes, as 32-bit words
	v := make([]uint32, words*n)
	x := make([]uint32, words)
	y := make([]uint32, words)
	for i := 0; i < p; i++ {
		block := b[i*128*r : (i+1)*128*r]
		for k := range x {
			x[k] = binary.LittleEndian.Uint32(block[4*k:])
		}
		for k := 0; k < n; k++ {
			copy(v[k*words:], x)
			blockMix(x, y, r)
			x, y = y, x
		}
		for k := 0; k < n; k++ {
			j := int(uint64(x[(2*r-1)*16])|uint64(x[(2*r-1)*16+1])<<32) & (n - 1)
			for w, word := range v[j*words : (j+1)*words] {
				x[w] ^= word
			}
			blockMix(x, y, r)
			x, y = y, x
		}
		for k, word := range x {
			binary.LittleEndian.PutUint32(block[4*k:], word)
		}
	}
	return pbkdf2.Key(sha256.New, string(password), b, 1, keyLen)
}

// blockMix is scryptBlockMix: in, 2r blocks of 16 words, mixed into out.
func blockMix(in, out []uint32, r int) {
	var x [16]uint32
	copy(x[:], in[(2*r-1)*16:])
	for i := 0; i < 2*r; i++ {
		for k := range x {
			x[k] ^= in[i*16+k]
		}
		salsa208(&x)
		// Even blocks fill the first half, odd ones the second.
		copy(out[(i/2+(i%2)*r)*16:], x[:])
	}
}

// salsa208 is the Salsa20/8 core.
func salsa208(b *[16]uint32) {
	x := *b
	quarter := func(a, b, c, d int) {
		x[b] ^= bits.RotateLeft32(x[a]+x[d], 7)
		x[c] ^= bits.RotateLeft32(x[b]+x[a], 9)
		x[d] ^= bits.RotateLeft32(x[c]+x[b], 13)
		x[a] ^= bits.RotateLeft32(x[d]+x[c], 18)
	}
	for i := 0; i < 8; i += 2 {
		quarter(0, 4, 8, 12)
		quarter(5, 9, 13, 1)
		quarter(10, 14, 2, 6)
		quarter(15, 3, 7, 11)
		quarter(0, 1, 2, 3)
		quarter(5, 6, 7, 4)
		quarter(10, 11, 8, 9)
		quarter(15, 12, 13, 14)
	}
	for i := range b {
		b[i] += x[i]
	}
}
