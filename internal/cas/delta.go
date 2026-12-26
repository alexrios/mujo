package cas

import (
	"encoding/binary"
	"fmt"
	"math"
)

// EncodeXORDelta encodes target relative to base as:
// [uint32_le target_len][xor(target[:common], base[:common])][target[common:]]
// When paired with Zstd, unchanged regions XOR to 0x00 and compress to ~0 bytes.
func EncodeXORDelta(base, target []byte) []byte {
	if uint64(len(target)) > math.MaxUint32 {
		panic(fmt.Sprintf("xor delta target length %d exceeds uint32 max", len(target)))
	}
	common := len(base)
	if len(target) < common {
		common = len(target)
	}
	out := make([]byte, 4+len(target))
	binary.LittleEndian.PutUint32(out[0:4], uint32(len(target)))
	payload := out[4:]
	for i := 0; i < common; i++ {
		payload[i] = base[i] ^ target[i]
	}
	if len(target) > common {
		copy(payload[common:], target[common:])
	}
	return out
}

// ApplyXORDelta reconstructs target from base and an XOR delta.
func ApplyXORDelta(base, delta []byte) ([]byte, error) {
	if len(delta) < 4 {
		return nil, fmt.Errorf("corrupt delta: shorter than 4-byte length header")
	}
	targetLen := int(binary.LittleEndian.Uint32(delta[0:4]))
	payload := delta[4:]
	if len(payload) != targetLen {
		return nil, fmt.Errorf("corrupt delta: header len %d != payload len %d", targetLen, len(payload))
	}
	common := len(base)
	if targetLen < common {
		common = targetLen
	}
	out := make([]byte, targetLen)
	for i := 0; i < common; i++ {
		out[i] = base[i] ^ payload[i]
	}
	if targetLen > common {
		copy(out[common:], payload[common:])
	}
	return out, nil
}
