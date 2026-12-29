package watch

import (
	"context"
	"unsafe"

	"golang.org/x/sys/windows"
)

// start watches the whole tree with one ReadDirectoryChangesW, in
// overlapped mode so that ctx can end it.
func start(ctx context.Context, root string, notify func(rel string), done func()) error {
	p, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return err
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		return err
	}
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		windows.CloseHandle(ev)
		return err
	}
	go func() {
		<-ctx.Done()
		windows.SetEvent(stop)
	}()
	go func() {
		defer done()
		defer windows.CloseHandle(stop)
		defer windows.CloseHandle(ev)
		defer windows.CloseHandle(h)
		buf := make([]byte, 256<<10)
		const filter = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
			windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE
		for {
			ov := windows.Overlapped{HEvent: ev}
			windows.ResetEvent(ev)
			if err := windows.ReadDirectoryChanges(h, &buf[0], uint32(len(buf)), true, filter, nil, &ov, 0); err != nil {
				return
			}
			which, err := windows.WaitForMultipleObjects([]windows.Handle{ev, stop}, false, windows.INFINITE)
			if err != nil || which != windows.WAIT_OBJECT_0 {
				windows.CancelIoEx(h, &ov)
				var n uint32
				windows.GetOverlappedResult(h, &ov, &n, true)
				return
			}
			var n uint32
			if err := windows.GetOverlappedResult(h, &ov, &n, false); err != nil {
				return
			}
			if n == 0 {
				// The buffer overflowed: changes were lost, so report one.
				notify("")
				continue
			}
			for off := uint32(0); ; {
				fi := (*windows.FileNotifyInformation)(unsafe.Pointer(&buf[off]))
				name := windows.UTF16ToString(unsafe.Slice(&fi.FileName, fi.FileNameLength/2))
				notify(name)
				if fi.NextEntryOffset == 0 {
					break
				}
				off += fi.NextEntryOffset
			}
		}
	}()
	return nil
}
