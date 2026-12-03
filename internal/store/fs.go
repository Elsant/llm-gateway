package store

import "io/fs"

// mustSub is fs.Sub for a directory that is embedded at compile time, so
// failure is a build mistake, not a runtime condition.
func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}
