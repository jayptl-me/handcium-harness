//go:build !unix

package setup

import "os"

func validPrivateTokenOwner(info os.FileInfo) error {
	return nil
}
