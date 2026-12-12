package cas

import (
	"encoding/binary"
	"io"

	"github.com/zeebo/blake3"
)

const (
	FastCDCThreshold = 128 * 1024      // use FastCDC for files >= 128 KiB
	FastCDCMinSize   = 16 * 1024       // 16 KiB
	FastCDCNormSize  = 64 * 1024       // 64 KiB target
	FastCDCMaxSize   = 256 * 1024      // 256 KiB
	fastCDCStreamBuf = 2 * 1024 * 1024 // 2 MiB cursor buffer to avoid per-chunk memmove

	// Normalized chunking masks for 64 KiB target (2^16):
	// maskS has 17 bits set (stricter, before 64 KiB)
	// maskL has 15 bits set (looser, at/after 64 KiB)
	fastCDCMaskS uint64 = 0x0000d90303530000
	fastCDCMaskL uint64 = 0x0000d90003530000
)

var gearTable [256]uint64

func init() {
	var seed [1]byte
	for i := 0; i < 256; i++ {
		seed[0] = byte(i)
		h := blake3.Sum256(seed[:])
		gearTable[i] = binary.LittleEndian.Uint64(h[:8])
	}
}

// FastCDCCutPoint finds the next content-defined chunk boundary in data.
func FastCDCCutPoint(data []byte) int {
	n := len(data)
	if n <= FastCDCMinSize {
		return n
	}
	maxLim := FastCDCMaxSize
	if n < maxLim {
		maxLim = n
	}
	normLim := FastCDCNormSize
	if maxLim < normLim {
		normLim = maxLim
	}

	var fp uint64
	i := FastCDCMinSize
	for ; i < normLim; i++ {
		fp = (fp << 1) + gearTable[data[i]]
		if (fp & fastCDCMaskS) == 0 {
			return i
		}
	}
	for ; i < maxLim; i++ {
		fp = (fp << 1) + gearTable[data[i]]
		if (fp & fastCDCMaskL) == 0 {
			return i
		}
	}
	return maxLim
}

// StreamFastCDC reads from r using a 2 MiB cursor buffer (compacting only when
// remaining unread bytes drop below FastCDCMaxSize) to eliminate per-chunk memmove.
func StreamFastCDC(r io.Reader, buf []byte, fn func(chunk []byte) error) error {
	if len(buf) < FastCDCMaxSize*2 {
		buf = make([]byte, fastCDCStreamBuf)
	}
	pos := 0
	filled := 0
	eof := false

	for {
		avail := filled - pos
		if !eof && avail < FastCDCMaxSize {
			if pos > 0 {
				if avail > 0 {
					copy(buf, buf[pos:filled])
				}
				filled = avail
				pos = 0
			}
			n, err := io.ReadFull(r, buf[filled:])
			filled += n
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				eof = true
			} else if err != nil {
				return err
			}
			avail = filled - pos
		}
		if avail == 0 {
			break
		}
		cut := FastCDCCutPoint(buf[pos:filled])
		if err := fn(buf[pos : pos+cut]); err != nil {
			return err
		}
		pos += cut
		if eof && pos >= filled {
			break
		}
	}
	return nil
}
