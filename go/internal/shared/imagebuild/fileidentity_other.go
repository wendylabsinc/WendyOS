//go:build !darwin && !linux

package imagebuild

import "io/fs"

// FileIdentityOf reports false: this platform's os.FileInfo carries no inode
// or ctime (Windows), so a same-size rewrite with a preserved mtime could not
// be told apart from an unchanged file. Every context file is read instead.
func FileIdentityOf(fs.FileInfo) (FileIdentity, bool) {
	return FileIdentity{}, false
}
