// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build !windows

package archive

import "os"

func createAbsolutePOSIXSymlink(target, linkPath string) error {
	return os.Symlink(target, linkPath)
}
