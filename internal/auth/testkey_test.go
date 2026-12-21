package auth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"strings"
)

// generateEd25519Keypair creates an OpenSSH-formatted ed25519 private key (PEM)
// and its matching public key line for tests.
func generateEd25519Keypair(comment string) (privPEM []byte, pubLine string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("generate ed25519 key: %w", err)
	}

	var checkBytes [4]byte
	if _, err := rand.Read(checkBytes[:]); err != nil {
		return nil, "", fmt.Errorf("read checkint entropy: %w", err)
	}
	checkInt := binary.BigEndian.Uint32(checkBytes[:])

	pubBlob := encodeOpenSSHPublicBlob(pub)

	var privSection bytes.Buffer
	writeUint32(&privSection, checkInt)
	writeUint32(&privSection, checkInt)
	writeSSHString(&privSection, []byte("ssh-ed25519"))
	writeSSHString(&privSection, pub)
	writeSSHString(&privSection, priv)
	writeSSHString(&privSection, []byte(comment))

	padLen := (8 - (privSection.Len() % 8)) % 8
	for i := 1; i <= padLen; i++ {
		privSection.WriteByte(byte(i))
	}

	var full bytes.Buffer
	full.WriteString(openSSHKeyMagic)
	writeSSHString(&full, []byte("none"))
	writeSSHString(&full, []byte("none"))
	writeSSHString(&full, nil)
	writeUint32(&full, 1)
	writeSSHString(&full, pubBlob)
	writeSSHString(&full, privSection.Bytes())

	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "OPENSSH PRIVATE KEY",
		Bytes: full.Bytes(),
	})

	pubB64 := base64.StdEncoding.EncodeToString(pubBlob)
	trimmedComment := strings.TrimSpace(comment)
	if trimmedComment != "" {
		pubLine = fmt.Sprintf("ssh-ed25519 %s %s\n", pubB64, trimmedComment)
	} else {
		pubLine = fmt.Sprintf("ssh-ed25519 %s\n", pubB64)
	}

	return pemBytes, pubLine, nil
}
