package cas

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"sort"

	"github.com/klauspost/compress/zstd"
)

var (
	mjcmMagic = []byte{'M', 'J', 'C', 'M', 1}
	mjciMagic = []byte{'M', 'J', 'C', 'I', 1}
)

func putVarint(w *bytes.Buffer, v uint64) {
	var b [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(b[:], v)
	w.Write(b[:n])
}

func putStr(w *bytes.Buffer, s string) {
	putVarint(w, uint64(len(s)))
	w.WriteString(s)
}

func putDigest32(w *bytes.Buffer, d Digest) {
	if d.IsZero() {
		putVarint(w, 0)
		return
	}
	putVarint(w, 32)
	w.Write(d[:])
}

type binReader struct {
	b   []byte
	pos int
}

func (r *binReader) uvarint() (uint64, error) {
	v, n := binary.Uvarint(r.b[r.pos:])
	if n <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	r.pos += n
	return v, nil
}

func (r *binReader) byte1() (byte, error) {
	if r.pos >= len(r.b) {
		return 0, io.ErrUnexpectedEOF
	}
	v := r.b[r.pos]
	r.pos++
	return v, nil
}

func (r *binReader) str() (string, error) {
	n, err := r.uvarint()
	if err != nil {
		return "", err
	}
	if n > uint64(len(r.b)-r.pos) {
		return "", io.ErrUnexpectedEOF
	}
	s := string(r.b[r.pos : r.pos+int(n)])
	r.pos += int(n)
	return s, nil
}

func (r *binReader) digest32() (Digest, error) {
	n, err := r.uvarint()
	if err != nil {
		return ZeroDigest, err
	}
	if n > uint64(len(r.b)-r.pos) {
		return ZeroDigest, io.ErrUnexpectedEOF
	}
	raw := r.b[r.pos : r.pos+int(n)]
	r.pos += int(n)
	if n == 0 {
		return ZeroDigest, nil
	}
	if n == 32 {
		var d Digest
		copy(d[:], raw)
		return d, nil
	}
	return ParseDigest(string(raw))
}

// EncodeManifestMJCM encodes CommitManifest in compact binary MJCM v1 + Zstd format.
func EncodeManifestMJCM(m *CommitManifest) ([]byte, error) {
	var raw bytes.Buffer
	raw.Grow(len(m.Entries)*96 + 64)

	putStr(&raw, m.Parent)
	putVarint(&raw, uint64(len(m.Parents)))
	for _, p := range m.Parents {
		putStr(&raw, p)
	}

	keys := make([]string, 0, len(m.Entries))
	for k := range m.Entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	putVarint(&raw, uint64(len(keys)))
	for _, k := range keys {
		e := m.Entries[k]
		putStr(&raw, k)
		switch e.Type {
		case "D":
			raw.WriteByte(1)
		case "L":
			raw.WriteByte(2)
		default:
			raw.WriteByte(3)
		}
		putVarint(&raw, uint64(e.Mode))
		putVarint(&raw, e.Size)
		putDigest32(&raw, e.FileHash)
		putStr(&raw, e.Target)
		putStr(&raw, e.HardlinkTo)

		putVarint(&raw, uint64(len(e.Chunks)))
		for _, c := range e.Chunks {
			putDigest32(&raw, c)
		}

		putVarint(&raw, uint64(len(e.Extents)))
		for _, ext := range e.Extents {
			putVarint(&raw, ext.Offset)
			putVarint(&raw, ext.Length)
			putVarint(&raw, uint64(len(ext.Chunks)))
			for _, c := range ext.Chunks {
				putDigest32(&raw, c)
			}
		}

		putVarint(&raw, uint64(len(e.Xattrs)))
		if len(e.Xattrs) > 0 {
			xkeys := make([]string, 0, len(e.Xattrs))
			for xk := range e.Xattrs {
				xkeys = append(xkeys, xk)
			}
			sort.Strings(xkeys)
			for _, xk := range xkeys {
				putStr(&raw, xk)
				putStr(&raw, e.Xattrs[xk])
			}
		}
	}

	enc := zstdEncPool.Get().(*zstd.Encoder)
	defer zstdEncPool.Put(enc)
	out := make([]byte, len(mjcmMagic), len(mjcmMagic)+raw.Len()/3+64)
	copy(out, mjcmMagic)
	out = enc.EncodeAll(raw.Bytes(), out)
	return out, nil
}

// DecodeManifest decodes MJCM v1 binary manifests.
func DecodeManifest(data []byte) (*CommitManifest, error) {
	if !bytes.HasPrefix(data, mjcmMagic) {
		return nil, fmt.Errorf("invalid manifest magic (expected MJCM\\x01)")
	}

	dec := zstdDecPool.Get().(*zstd.Decoder)
	raw, err := dec.DecodeAll(data[len(mjcmMagic):], nil)
	zstdDecPool.Put(dec)
	if err != nil {
		return nil, fmt.Errorf("mjcm zstd decode: %w", err)
	}

	r := &binReader{b: raw}
	parent, err := r.str()
	if err != nil {
		return nil, err
	}
	np, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	var parents []string
	if np > 0 {
		if np > uint64(len(r.b)-r.pos) {
			return nil, io.ErrUnexpectedEOF
		}
		parents = make([]string, np)
		for i := range parents {
			parents[i], err = r.str()
			if err != nil {
				return nil, err
			}
		}
	}
	ne, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	if ne > uint64(len(r.b)-r.pos) {
		return nil, io.ErrUnexpectedEOF
	}
	entries := make(map[string]ManifestEntry, ne)
	for i := uint64(0); i < ne; i++ {
		path, err := r.str()
		if err != nil {
			return nil, err
		}
		tb, err := r.byte1()
		if err != nil {
			return nil, err
		}
		var tstr string
		switch tb {
		case 1:
			tstr = "D"
		case 2:
			tstr = "L"
		case 3:
			tstr = "F"
		default:
			return nil, fmt.Errorf("invalid mjcm entry type %d", tb)
		}
		mode, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		size, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		fhash, err := r.digest32()
		if err != nil {
			return nil, err
		}
		target, err := r.str()
		if err != nil {
			return nil, err
		}
		hl, err := r.str()
		if err != nil {
			return nil, err
		}
		nc, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		var chunks []Digest
		if nc > 0 {
			if nc > uint64(len(r.b)-r.pos) {
				return nil, io.ErrUnexpectedEOF
			}
			chunks = make([]Digest, nc)
			for j := range chunks {
				chunks[j], err = r.digest32()
				if err != nil {
					return nil, err
				}
			}
		}
		nexts, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		var extents []DataExtent
		if nexts > 0 {
			if nexts > uint64(len(r.b)-r.pos) {
				return nil, io.ErrUnexpectedEOF
			}
			extents = make([]DataExtent, nexts)
			for j := range extents {
				off, err := r.uvarint()
				if err != nil {
					return nil, err
				}
				ln, err := r.uvarint()
				if err != nil {
					return nil, err
				}
				ec, err := r.uvarint()
				if err != nil {
					return nil, err
				}
				if ec > uint64(len(r.b)-r.pos) {
					return nil, io.ErrUnexpectedEOF
				}
				echunks := make([]Digest, ec)
				for k := range echunks {
					echunks[k], err = r.digest32()
					if err != nil {
						return nil, err
					}
				}
				extents[j] = DataExtent{Offset: off, Length: ln, Chunks: echunks}
			}
		}
		nx, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		var xattrs map[string]string
		if nx > 0 {
			if nx > uint64(len(r.b)-r.pos) {
				return nil, io.ErrUnexpectedEOF
			}
			xattrs = make(map[string]string, nx)
			for j := uint64(0); j < nx; j++ {
				xk, err := r.str()
				if err != nil {
					return nil, err
				}
				xv, err := r.str()
				if err != nil {
					return nil, err
				}
				xattrs[xk] = xv
			}
		}
		entries[path] = ManifestEntry{
			Type:       tstr,
			Mode:       uint32(mode),
			Size:       size,
			FileHash:   fhash,
			Target:     target,
			HardlinkTo: hl,
			Chunks:     chunks,
			Extents:    extents,
			Xattrs:     xattrs,
		}
	}

	return &CommitManifest{Parent: parent, Parents: parents, Entries: entries}, nil
}

// EncodeIndexMJCI encodes StoreIndex in compact binary MJCI v1 + Zstd format.
func EncodeIndexMJCI(idx *StoreIndex) ([]byte, error) {
	var raw bytes.Buffer
	raw.Grow(len(idx.Chunks)*72 + 16)
	putVarint(&raw, uint64(len(idx.Chunks)))
	for dig, loc := range idx.Chunks {
		putDigest32(&raw, dig)
		putStr(&raw, loc.PackID)
		putVarint(&raw, loc.Offset)
		putVarint(&raw, uint64(loc.CompLen))
		putVarint(&raw, uint64(loc.RawLen))
		if loc.Compress == "zstd" {
			raw.WriteByte(1)
		} else {
			raw.WriteByte(0)
		}
		putDigest32(&raw, loc.DeltaBase)
		raw.WriteByte(loc.DeltaDepth)
	}
	enc := zstdEncPool.Get().(*zstd.Encoder)
	defer zstdEncPool.Put(enc)
	out := make([]byte, len(mjciMagic), len(mjciMagic)+raw.Len()/2+64)
	copy(out, mjciMagic)
	out = enc.EncodeAll(raw.Bytes(), out)
	return out, nil
}

// DecodeIndex decodes MJCI v1 binary indexes.
func DecodeIndex(data []byte) (*StoreIndex, error) {
	if !bytes.HasPrefix(data, mjciMagic) {
		return nil, fmt.Errorf("invalid index magic (expected MJCI\\x01)")
	}
	dec := zstdDecPool.Get().(*zstd.Decoder)
	raw, err := dec.DecodeAll(data[len(mjciMagic):], nil)
	zstdDecPool.Put(dec)
	if err != nil {
		return nil, fmt.Errorf("mjci zstd decode: %w", err)
	}
	r := &binReader{b: raw}
	n, err := r.uvarint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(r.b)-r.pos) {
		return nil, io.ErrUnexpectedEOF
	}
	chunks := make(map[Digest]ChunkLoc, n)
	for i := uint64(0); i < n; i++ {
		dig, err := r.digest32()
		if err != nil {
			return nil, err
		}
		pid, err := r.str()
		if err != nil {
			return nil, err
		}
		off, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		clen, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		rlen, err := r.uvarint()
		if err != nil {
			return nil, err
		}
		cb, err := r.byte1()
		if err != nil {
			return nil, err
		}
		var comp string
		switch cb {
		case 0:
			comp = "none"
		case 1:
			comp = "zstd"
		default:
			return nil, fmt.Errorf("invalid mjci compression tag %d", cb)
		}
		dbase, err := r.digest32()
		if err != nil {
			return nil, err
		}
		ddepth, err := r.byte1()
		if err != nil {
			return nil, err
		}
		chunks[dig] = ChunkLoc{
			PackID:     pid,
			Offset:     off,
			CompLen:    uint32(clen),
			RawLen:     uint32(rlen),
			Compress:   comp,
			DeltaBase:  dbase,
			DeltaDepth: ddepth,
		}
	}
	return &StoreIndex{Chunks: chunks}, nil
}
