package app

import (
	"embed"
	"io/fs"
)

// Migrations returns the "migrations" directory of an embedded FS.
func Migrations(efs embed.FS) fs.FS {
	sub, err := fs.Sub(efs, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}
