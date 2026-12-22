package imagebuild

import (
	"io/fs"
	"syscall"
)

// FileIdentityOf returns info's identity, or false when info did not come
// from a stat of a local file.
func FileIdentityOf(info fs.FileInfo) (FileIdentity, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return FileIdentity{}, false
	}
	return FileIdentity{
		Size:    st.Size,
		MtimeNs: st.Mtimespec.Nano(),
		CtimeNs: st.Ctimespec.Nano(),
		Dev:     uint64(st.Dev),
		Ino:     st.Ino,
	}, true
}
