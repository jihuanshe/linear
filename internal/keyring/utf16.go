package keyring

import (
	"encoding/binary"
	"fmt"
	"unicode/utf16"
)

// EncodeUTF16LE encodes s as little-endian UTF-16 bytes without a trailing NUL
// terminator, matching v1 src/keyring/windows.ts (blobSize = password.length * 2).
func EncodeUTF16LE(s string) []byte {
	units := utf16.Encode([]rune(s))
	buf := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(buf[i*2:], u)
	}
	return buf
}

// DecodeUTF16LE decodes little-endian UTF-16 bytes stored in Windows
// Credential Manager. Odd-length blobs are rejected as corrupt instead of
// silently truncated.
func DecodeUTF16LE(blob []byte) (string, error) {
	if len(blob)%2 != 0 {
		return "", fmt.Errorf("corrupt UTF-16LE credential blob: odd byte length %d", len(blob))
	}
	units := make([]uint16, len(blob)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(blob[i*2:])
	}
	return string(utf16.Decode(units)), nil
}

// WindowsTargetName returns the v1-compatible Generic Credential target name.
func WindowsTargetName(service, account string) string {
	return service + ":" + account
}
