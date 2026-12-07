//go:build windows

package gpulease

import (
	"encoding/binary"
	"testing"
)

func TestDecodeUTF16LEHandlesEmptyAndOddLengths(t *testing.T) {
	if got := decodeUTF16LE(nil); got != "" {
		t.Fatalf("nil = %q, want empty", got)
	}
	if got := decodeUTF16LE([]byte{0x41}); got != "" {
		t.Fatalf("1-byte odd = %q, want empty", got)
	}
	// "hi" + trailing odd byte 0xFF must decode "hi" without panicking.
	raw := make([]byte, 5)
	binary.LittleEndian.PutUint16(raw[0:], uint16('h'))
	binary.LittleEndian.PutUint16(raw[2:], uint16('i'))
	raw[4] = 0xFF
	if got := decodeUTF16LE(raw); got != "hi" {
		t.Fatalf("odd-length UTF-16LE = %q, want %q", got, "hi")
	}
}
