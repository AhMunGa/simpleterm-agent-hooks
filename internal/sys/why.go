package sys

import (
	"errors"
	"io/fs"
)

// Why names a file error in one word, without its text, which may hold a path of another user's.
func Why(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "permission"
	case NoSpace(err):
		return "no-space"
	case ReadOnly(err):
		return "read-only"
	case errors.Is(err, fs.ErrNotExist):
		return "not-found"
	case errors.Is(err, fs.ErrExist):
		return "exists"
	}
	return "failed"
}
