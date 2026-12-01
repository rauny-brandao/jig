// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build windows

package archive

import "syscall"

func createAbsolutePOSIXSymlink(target, linkPath string) error {
	linkUTF16, err := syscall.UTF16PtrFromString(linkPath)
	if err != nil {
		return err
	}
	targetUTF16, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	flags := uint32(0x2)
	if err := syscall.CreateSymbolicLink(linkUTF16, targetUTF16, flags); err != nil {
		return syscall.CreateSymbolicLink(linkUTF16, targetUTF16, 0)
	}
	return nil
}
