package systemupdate

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Same pinned release signing key as wait-agent-main/update and install-wait.sh.
const releaseSignaturePublicKeyPEM = `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE29f9FZIEMzvfTiaJGd6zPgpOZnIL
jndWyXnh3jM+TWNVvBarlcPGAEDxmIQAAYel8QIDJgzIs7xSKE9oLtvmmg==
-----END PUBLIC KEY-----`

var releaseSignaturePublicKey = mustParseReleaseSignaturePublicKey(releaseSignaturePublicKeyPEM)

func mustParseReleaseSignaturePublicKey(publicKeyPEM string) *ecdsa.PublicKey {
	block, _ := pem.Decode([]byte(publicKeyPEM))
	if block == nil {
		panic("failed to decode release signature public key PEM")
	}
	parsedKey, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		panic(fmt.Sprintf("failed to parse release signature public key: %v", err))
	}
	publicKey, ok := parsedKey.(*ecdsa.PublicKey)
	if !ok {
		panic(fmt.Sprintf("release signature public key is %T, want *ecdsa.PublicKey", parsedKey))
	}
	return publicKey
}

func verifyReleaseSignatureDigest(digest, signature []byte) error {
	if len(signature) == 0 || len(signature) > maxSignatureBytes {
		return fmt.Errorf("%w: invalid signature length %d", ErrSignature, len(signature))
	}
	if !ecdsa.VerifyASN1(releaseSignaturePublicKey, digest, signature) {
		return fmt.Errorf("%w: ecdsa signature verification failed", ErrSignature)
	}
	return nil
}

func verifyReleaseSignature(data, signature []byte) error {
	digest := sha256.Sum256(data)
	return verifyReleaseSignatureDigest(digest[:], signature)
}

func readRegularFileLimited(path string, maxBytes int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, mapPathError(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular non-symlink file", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, mapPathError(err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, mapPathError(err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), ErrResponseTooLarge)
	}
	return data, nil
}

func lookupChecksumEntry(sumsData []byte, targetAsset string) (string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(sumsData))
	var matched string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		if len(sum) != sha256.Size*2 {
			continue
		}
		if _, err := hex.DecodeString(sum); err != nil {
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(fields[1], "*"), "./")
		if name == targetAsset || strings.HasSuffix(name, "/"+targetAsset) {
			if matched != "" && matched != sum {
				return "", fmt.Errorf("%w: conflicting %s entries for %s", ErrChecksum, releaseChecksumsAsset, targetAsset)
			}
			matched = sum
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("parse %s: %w", releaseChecksumsAsset, err)
	}
	if matched == "" {
		return "", fmt.Errorf("%w: signed %s has no entry for %s", ErrChecksum, releaseChecksumsAsset, targetAsset)
	}
	return matched, nil
}

func hashRegularFile(path string, maxBytes int64) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", mapPathError(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must be a regular non-symlink file", filepath.Base(path))
	}
	if info.Size() <= 0 {
		return "", fmt.Errorf("%s is empty", filepath.Base(path))
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return "", fmt.Errorf("%s: %w", filepath.Base(path), ErrResponseTooLarge)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", mapPathError(err)
	}
	defer f.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, io.LimitReader(f, maxBytes+1)); err != nil {
		return "", mapPathError(err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// verifyReleaseArtifactsDir checks a directory containing:
//
//	<asset>, <asset>.sig, SHA256SUMS.txt, SHA256SUMS.txt.sig
//
// It verifies the checksums manifest signature, the binary SHA-256 against the
// signed manifest and the binary detached ECDSA signature. It returns the
// signed binary SHA-256 on success.
func verifyReleaseArtifactsDir(dir, assetName string) (string, error) {
	if assetName == "" || strings.ContainsAny(assetName, `/\`) {
		return "", fmt.Errorf("%w: invalid asset name %q", ErrStagingInvalid, assetName)
	}
	checksumsPath := filepath.Join(dir, releaseChecksumsAsset)
	checksumsSigPath := checksumsPath + signatureAssetSuffix
	binaryPath := filepath.Join(dir, assetName)
	binarySigPath := binaryPath + signatureAssetSuffix

	checksums, err := readRegularFileLimited(checksumsPath, maxChecksumsBytes)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", releaseChecksumsAsset, err)
	}
	if len(checksums) == 0 {
		return "", fmt.Errorf("%w: %s is empty", ErrStagingInvalid, releaseChecksumsAsset)
	}
	checksumsSig, err := readRegularFileLimited(checksumsSigPath, maxSignatureBytes)
	if err != nil {
		return "", fmt.Errorf("read %s%s: %w", releaseChecksumsAsset, signatureAssetSuffix, err)
	}
	if err := verifyReleaseSignature(checksums, checksumsSig); err != nil {
		return "", fmt.Errorf("verify %s signature: %w", releaseChecksumsAsset, err)
	}
	expectedHex, err := lookupChecksumEntry(checksums, assetName)
	if err != nil {
		return "", err
	}

	binarySig, err := readRegularFileLimited(binarySigPath, maxSignatureBytes)
	if err != nil {
		return "", fmt.Errorf("read %s%s: %w", assetName, signatureAssetSuffix, err)
	}
	actualHex, err := hashRegularFile(binaryPath, maxMonitorBinaryBytes)
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", assetName, err)
	}
	if !strings.EqualFold(actualHex, expectedHex) {
		return "", fmt.Errorf("%w: %s SHA-256 mismatch (got %s, want %s)", ErrChecksum, assetName, actualHex, expectedHex)
	}
	digest, err := hex.DecodeString(actualHex)
	if err != nil {
		return "", fmt.Errorf("%w: invalid binary digest", ErrChecksum)
	}
	if err := verifyReleaseSignatureDigest(digest, binarySig); err != nil {
		return "", fmt.Errorf("verify %s signature: %w", assetName, err)
	}
	return actualHex, nil
}
