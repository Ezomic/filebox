//go:build linux

package system

import (
	"log"
	"os/user"
)

// ThumbUser is the account setup.sh makes for the thumbnail tools, with a sudo rule that lets the panel run them as it.
const ThumbUser = "filebox-thumb"

// NewThumbnailer runs the tools as ThumbUser once setup.sh has made it. The account is looked up rather than passed
// in by the start script, so a rolled back binary still starts with the newer script.
func NewThumbnailer() Thumbnailer {
	thumbnailer := NewExecThumbnailer()
	if _, err := user.Lookup(ThumbUser); err != nil {
		log.Printf("thumbnails: no %s account, the tools run as the panel itself", ThumbUser)
		return thumbnailer
	}
	thumbnailer.RunAs = ThumbUser

	return thumbnailer
}
