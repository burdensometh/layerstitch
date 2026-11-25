package roots

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"layerstitch/layers"
)

func readMetadata(name string, info fs.FileInfo, stat *syscall.Stat_t) (layers.Metadata, error) {
	value := layers.Metadata{Mode: uint32(stat.Mode) & 07777, UID: int(stat.Uid), GID: int(stat.Gid), MTime: info.ModTime().UnixNano()}
	if info.Mode()&fs.ModeSymlink != 0 {
		return value, nil
	}
	size, err := syscall.Listxattr(name, nil)
	if errors.Is(err, syscall.ENOTSUP) {
		return value, nil
	}
	if err != nil || size == 0 {
		return value, err
	}
	buffer := make([]byte, size)
	n, err := syscall.Listxattr(name, buffer)
	if err != nil {
		return value, err
	}
	for _, key := range strings.Split(string(buffer[:n]), "\x00") {
		if !strings.HasPrefix(key, "user.") {
			continue
		}
		size, err := syscall.Getxattr(name, key, nil)
		if err != nil {
			return value, err
		}
		data := make([]byte, size)
		count, err := syscall.Getxattr(name, key, data)
		if err != nil {
			return value, err
		}
		if value.Xattrs == nil {
			value.Xattrs = map[string]string{}
		}
		value.Xattrs[key] = base64.StdEncoding.EncodeToString(data[:count])
	}
	return value, nil
}

func fileMode(mode uint32) fs.FileMode {
	result := fs.FileMode(mode & 0777)
	if mode&04000 != 0 {
		result |= fs.ModeSetuid
	}
	if mode&02000 != 0 {
		result |= fs.ModeSetgid
	}
	if mode&01000 != 0 {
		result |= fs.ModeSticky
	}
	return result
}

func applyMetadata(name string, kind layers.Kind, metadata layers.Metadata) error {
	info, err := os.Lstat(name)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("metadata requires Linux stat")
	}
	if int(stat.Uid) != metadata.UID || int(stat.Gid) != metadata.GID {
		if err := os.Lchown(name, metadata.UID, metadata.GID); err != nil {
			return fmt.Errorf("apply ownership to %s: %w", name, err)
		}
	}
	if kind != layers.Symlink {
		if err := os.Chmod(name, fileMode(metadata.Mode)); err != nil {
			return err
		}
		for key, value := range metadata.Xattrs {
			bytes, err := base64.StdEncoding.DecodeString(value)
			if err != nil {
				return err
			}
			if err := syscall.Setxattr(name, key, bytes, 0); err != nil {
				return fmt.Errorf("apply xattr %s: %w", key, err)
			}
		}
	}
	return setTime(name, metadata.MTime)
}

func setTime(path string, nanos int64) error {
	ptr, err := syscall.BytePtrFromString(path)
	if err != nil {
		return err
	}
	instant := syscall.NsecToTimespec(nanos)
	times := [2]syscall.Timespec{instant, instant}
	const noFollow = 0x100
	_, _, errno := syscall.Syscall6(syscall.SYS_UTIMENSAT, ^uintptr(99), uintptr(unsafe.Pointer(ptr)), uintptr(unsafe.Pointer(&times[0])), noFollow, 0, 0)
	runtime.KeepAlive(ptr)
	runtime.KeepAlive(times)
	if errno != 0 {
		return errno
	}
	return nil
}
