package drivers

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/lxc/incus/v7/internal/linux"
)

// groupStorage pins the identity of the native checkpoint directory created for this group.
// Native pruning forgets live VMs but retains tree metadata. Only its owning root group can remove it.
type groupStorage struct {
	Directory string
	Device    uint64
	Inode     uint64
}

// nativeGroupRoot resolves K7D_TREE_ROOT from the process serving the configured control socket.
func nativeGroupRoot() (string, int, int, error) {
	conn, err := net.DialTimeout("unix", k7dSocketPath, 5*time.Second)
	if err != nil {
		return "", 0, 0, err
	}
	defer func() { _ = conn.Close() }()
	peer, err := linux.GetUcred(conn.(*net.UnixConn))
	if err != nil {
		return "", 0, 0, err
	}
	proc := fmt.Sprintf("/proc/%d", peer.Pid)
	env, err := os.ReadFile(filepath.Join(proc, "environ"))
	if err != nil {
		return "", 0, 0, fmt.Errorf("Failed determining k7d tree root: %w", err)
	}
	path := "/var/lib/k7d/trees"
	for _, v := range bytes.Split(env, []byte{0}) {
		if value, ok := bytes.CutPrefix(v, []byte("K7D_TREE_ROOT=")); ok {
			path = string(value)
			break
		}
	}
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return "", 0, 0, errors.New("k7d tree root must be an absolute directory")
	}
	// k7d and Incus must share the storage tree, including when either service has its own mount namespace.
	checkPath := path
	if _, err = os.Stat(path); os.IsNotExist(err) {
		checkPath = filepath.Dir(path)
	}
	host, err := os.Stat(checkPath)
	if err != nil {
		return "", 0, 0, err
	}
	ns, err := os.Stat(filepath.Join(proc, "root", checkPath))
	if err != nil {
		return "", 0, 0, err
	}
	if !host.IsDir() || !os.SameFile(host, ns) {
		return "", 0, 0, errors.New("k7d tree storage must be visible to Incus")
	}
	if _, err = os.Stat(path); os.IsNotExist(err) {
		err = os.Mkdir(path, 0750)
		if err != nil {
			return "", 0, 0, err
		}
		if err = os.Chown(path, int(peer.Uid), int(peer.Gid)); err != nil {
			return "", 0, 0, err
		}
	}
	return path, int(peer.Uid), int(peer.Gid), nil
}

// reserveStorage records the exact directory before any VM creation or native adoption.
func (g *k7dGroup) reserveStorage() (err error) {
	root, uid, gid, err := nativeGroupRoot()
	if err != nil {
		return err
	}
	if _, err = uuid.Parse(g.Tree); err != nil {
		return err
	}
	path := filepath.Join(root, g.Tree)
	g.Storage = &groupStorage{Directory: path}
	// Journal the intent before allocating the directory. Publish only after journaling its inode.
	g.Stage = "reserving"
	if err = g.save(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if cleanupErr := g.removeStorage(); cleanupErr != nil {
				err = errors.Join(err, cleanupErr)
			} else {
				err = errors.Join(err, g.remove())
			}
		}
	}()
	stage := g.stagingDirectory()
	if err = os.Mkdir(stage, 0750); err != nil {
		return err
	}
	if err = os.Chown(stage, uid, gid); err != nil {
		return err
	}
	info, err := os.Lstat(stage)
	if err != nil {
		return err
	}
	st := info.Sys().(*syscall.Stat_t)
	g.Storage.Device = uint64(st.Dev)
	g.Storage.Inode = st.Ino
	if err = g.save(); err != nil {
		return err
	}
	if err = unix.Renameat2(unix.AT_FDCWD, stage, unix.AT_FDCWD, path, unix.RENAME_NOREPLACE); err != nil {
		return err
	}
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err = dir.Sync(); err != nil {
		return err
	}
	g.Stage = "preparing"
	return g.save()
}

func (g *k7dGroup) stagingDirectory() string {
	return filepath.Join(filepath.Dir(g.Storage.Directory), ".incus-"+g.Tree)
}

func (g *k7dGroup) removeStorage() error {
	if g.Storage == nil {
		return nil
	}
	if _, err := uuid.Parse(g.Tree); err != nil || filepath.Base(g.Storage.Directory) != g.Tree {
		return errors.New("Invalid group checkpoint storage identity")
	}
	if g.Storage.Inode == 0 {
		// Publication requires a durable inode. At this point only the empty staging
		// directory can exist, and a nonempty directory must remain untouched.
		err := os.Remove(g.stagingDirectory())
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, path := range []string{g.Storage.Directory, g.stagingDirectory()} {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		if !info.IsDir() || uint64(st.Dev) != g.Storage.Device || st.Ino != g.Storage.Inode {
			return errors.New("The native checkpoint directory has a different identity")
		}
		return os.RemoveAll(path)
	}
	return nil
}
