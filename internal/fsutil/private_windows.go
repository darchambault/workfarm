package fsutil

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// PrivateDir makes a folder that only this user, administrators and Windows
// itself can open, or closes one that is there, with everything in it. The
// parent's permissions no longer count: %LOCALAPPDATA% can be open to other
// accounts.
func PrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	// SIDs, because the names of groups differ by language.
	sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf(
		"D:P(A;OICI;FA;;;%s)(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)", user.User.Sid))
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		return fmt.Errorf("close %s to other accounts: %w", dir, err)
	}
	return nil
}
