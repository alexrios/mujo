package overlay

import (
	"io"
	"os"

	"mujo/internal/reflink"
)

func CloneOrCopyFile(src, dst string, mode os.FileMode) (reflinked bool, bytesCopied uint64, err error) {
	sf, err := os.Open(src)
	if err != nil {
		return false, 0, err
	}
	defer sf.Close()

	// Create writable so user.* xattrs can be copied on Linux before final chmod.
	df, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm()|0o600)
	if err != nil {
		return false, 0, err
	}

	if err := reflink.Clone(sf, df); err == nil {
		_ = df.Close()
		if xerr := copyUserXattrs(src, dst); xerr != nil {
			return true, 0, xerr
		}
		_ = os.Chmod(dst, mode.Perm())
		return true, 0, nil
	}

	n, copyErr := io.Copy(df, sf)
	closeErr := df.Close()
	if copyErr != nil {
		return false, 0, copyErr
	}
	if closeErr != nil {
		return false, 0, closeErr
	}
	if xerr := copyUserXattrs(src, dst); xerr != nil {
		return false, uint64(n), xerr
	}
	_ = os.Chmod(dst, mode.Perm())
	return false, uint64(n), nil
}
