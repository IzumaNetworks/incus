package drivers

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestK7dGroupStorageOwnership(t *testing.T) {
	dir := t.TempDir()
	tree := uuid.NewString()
	path := filepath.Join(dir, tree)
	require.NoError(t, os.Mkdir(path, 0700))
	info, err := os.Stat(path)
	require.NoError(t, err)
	st := info.Sys().(*syscall.Stat_t)
	g := k7dGroup{Tree: tree, Storage: &groupStorage{Directory: path, Device: uint64(st.Dev), Inode: st.Ino}}

	other := path + "-old"
	require.NoError(t, os.Rename(path, other))
	require.NoError(t, os.Mkdir(path, 0700))
	require.Error(t, g.removeStorage())
	require.DirExists(t, path)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(other, path))
	require.Error(t, g.removeStorage())
	require.DirExists(t, other)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(other, path))
	require.NoError(t, g.removeStorage())
	require.NoDirExists(t, path)
	require.NoError(t, g.removeStorage())
}
