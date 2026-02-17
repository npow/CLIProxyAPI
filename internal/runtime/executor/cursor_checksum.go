package executor

import (
	"encoding/base64"
	"time"
)

// generateCursorChecksum produces the x-cursor-checksum header value.
// Algorithm (Jyh Cipher):
//  1. ts = time.Now().UnixMilli() / 1_000_000
//  2. Break into 6 bytes: ts >> 40 & 0xFF, ts >> 32 & 0xFF, ... ts & 0xFF
//  3. XOR chain: key=165, for each byte: newByte = (byte XOR key + i) % 256, key = newByte
//  4. Base64 URL-safe encode (no padding) + machineID
func generateCursorChecksum(machineID string) string {
	return generateCursorChecksumAtMillis(machineID, time.Now().UnixMilli())
}

// generateCursorChecksumAtMillis produces the checksum for a specific unix timestamp in milliseconds.
// Exported for testing with deterministic timestamps.
func generateCursorChecksumAtMillis(machineID string, unixMillis int64) string {
	ts := unixMillis / 1_000_000

	// Break timestamp into 6 bytes (big-endian)
	rawBytes := [6]byte{
		byte((ts >> 40) & 0xFF),
		byte((ts >> 32) & 0xFF),
		byte((ts >> 24) & 0xFF),
		byte((ts >> 16) & 0xFF),
		byte((ts >> 8) & 0xFF),
		byte(ts & 0xFF),
	}

	// XOR cipher chain
	key := byte(165)
	encrypted := [6]byte{}
	for i := 0; i < 6; i++ {
		newByte := byte((int(rawBytes[i]^key) + i) % 256)
		encrypted[i] = newByte
		key = newByte
	}

	encoded := base64.RawURLEncoding.EncodeToString(encrypted[:])
	return encoded + machineID
}
