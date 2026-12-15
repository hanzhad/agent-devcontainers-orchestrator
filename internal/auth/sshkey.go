package auth

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"strings"
)

const openSSHKeyMagic = "openssh-key-v1\x00"

// generateEd25519Keypair creates an OpenSSH-formatted ed25519 private key (PEM)
// and its matching public key line.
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
	writeSSHString(&privSection, priv) // Go ed25519.PrivateKey is seed(32) || pub(32).
	writeSSHString(&privSection, []byte(comment))

	// OpenSSH unencrypted blocks require 8-byte alignment with 1..N padding bytes.
	padLen := (8 - (privSection.Len() % 8)) % 8
	for i := 1; i <= padLen; i++ {
		privSection.WriteByte(byte(i))
	}

	var full bytes.Buffer
	full.WriteString(openSSHKeyMagic)
	writeSSHString(&full, []byte("none")) // ciphername
	writeSSHString(&full, []byte("none")) // kdfname
	writeSSHString(&full, nil)            // kdfoptions
	writeUint32(&full, 1)                 // number of keys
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

func encodeOpenSSHPublicBlob(pub ed25519.PublicKey) []byte {
	var b bytes.Buffer
	writeSSHString(&b, []byte("ssh-ed25519"))
	writeSSHString(&b, pub)
	return b.Bytes()
}

func writeUint32(b *bytes.Buffer, v uint32) {
	var raw [4]byte
	binary.BigEndian.PutUint32(raw[:], v)
	b.Write(raw[:])
}

func writeSSHString(b *bytes.Buffer, data []byte) {
	writeUint32(b, uint32(len(data)))
	b.Write(data)
}

// deriveSSHPublicKey extracts the OpenSSH public key line from a private key PEM.
func deriveSSHPublicKey(privBytes []byte) (string, error) {
	block, _ := pem.Decode(privBytes)
	if block == nil {
		return "", fmt.Errorf("invalid SSH private key: no PEM block found")
	}

	switch block.Type {
	case "OPENSSH PRIVATE KEY":
		return derivePublicKeyFromOpenSSH(block.Bytes)
	case "RSA PRIVATE KEY":
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return "", fmt.Errorf("parse RSA private key: %w", err)
		}
		return formatRSASSHPublicKey(&key.PublicKey), nil
	case "PRIVATE KEY":
		anyKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return "", fmt.Errorf("parse PKCS8 private key: %w", err)
		}
		switch k := anyKey.(type) {
		case *rsa.PrivateKey:
			return formatRSASSHPublicKey(&k.PublicKey), nil
		case ed25519.PrivateKey:
			pub := k.Public().(ed25519.PublicKey)
			blob := encodeOpenSSHPublicBlob(pub)
			return fmt.Sprintf("ssh-ed25519 %s\n", base64.StdEncoding.EncodeToString(blob)), nil
		}
	}

	return derivePublicKeyWithSSHKeygen(privBytes)
}

func derivePublicKeyFromOpenSSH(raw []byte) (string, error) {
	if !bytes.HasPrefix(raw, []byte(openSSHKeyMagic)) {
		return "", fmt.Errorf("invalid OpenSSH private key header")
	}
	rest := raw[len(openSSHKeyMagic):]
	var err error
	// Skip ciphername, kdfname, kdfoptions.
	for i := 0; i < 3; i++ {
		_, rest, err = readSSHString(rest)
		if err != nil {
			return "", fmt.Errorf("parse OpenSSH private key header: %w", err)
		}
	}
	numKeys, rest, err := readUint32(rest)
	if err != nil {
		return "", fmt.Errorf("read OpenSSH key count: %w", err)
	}
	if numKeys < 1 {
		return "", fmt.Errorf("OpenSSH private key contains no keys")
	}
	pubBlob, _, err := readSSHString(rest)
	if err != nil || len(pubBlob) == 0 {
		return "", fmt.Errorf("read OpenSSH public key blob: %w", err)
	}
	keyTypeBytes, _, err := readSSHString(pubBlob)
	if err != nil || len(keyTypeBytes) == 0 {
		return "", fmt.Errorf("read OpenSSH public key type: %w", err)
	}
	keyType := string(keyTypeBytes)
	if strings.ContainsAny(keyType, " \t\r\n") {
		return "", fmt.Errorf("invalid OpenSSH public key type %q", keyType)
	}
	return fmt.Sprintf("%s %s\n", keyType, base64.StdEncoding.EncodeToString(pubBlob)), nil
}

func formatRSASSHPublicKey(pub *rsa.PublicKey) string {
	var b bytes.Buffer
	writeSSHString(&b, []byte("ssh-rsa"))
	writeSSHString(&b, encodeSSHMPInt(big.NewInt(int64(pub.E))))
	writeSSHString(&b, encodeSSHMPInt(pub.N))
	return fmt.Sprintf("ssh-rsa %s\n", base64.StdEncoding.EncodeToString(b.Bytes()))
}

func encodeSSHMPInt(n *big.Int) []byte {
	if n == nil || n.Sign() == 0 {
		return nil
	}
	raw := n.Bytes()
	if raw[0]&0x80 != 0 {
		out := make([]byte, len(raw)+1)
		copy(out[1:], raw)
		return out
	}
	return raw
}

func readUint32(b []byte) (uint32, []byte, error) {
	if len(b) < 4 {
		return 0, nil, fmt.Errorf("unexpected EOF reading uint32")
	}
	return binary.BigEndian.Uint32(b[:4]), b[4:], nil
}

func readSSHString(b []byte) ([]byte, []byte, error) {
	n, rest, err := readUint32(b)
	if err != nil {
		return nil, nil, err
	}
	if uint64(n) > uint64(len(rest)) {
		return nil, nil, fmt.Errorf("unexpected EOF reading ssh string of length %d", n)
	}
	return rest[:n], rest[n:], nil
}

func derivePublicKeyWithSSHKeygen(privBytes []byte) (string, error) {
	tmp, err := os.CreateTemp("", "signing-key-*")
	if err != nil {
		return "", fmt.Errorf("create temp key file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp key file: %w", err)
	}
	if _, err := tmp.Write(privBytes); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp key file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp key file: %w", err)
	}

	out, err := exec.Command("ssh-keygen", "-y", "-f", tmpPath).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("derive public key with ssh-keygen: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return "", fmt.Errorf("ssh-keygen returned empty public key")
	}
	return line + "\n", nil
}
