//go:build windows

package tools

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/PHPCraftdream/rush/internal/agent/tools/libraryroot"

	"github.com/stretchr/testify/require"
)

func TestLibraryVirtualRootContainmentIsCaseInsensitiveOnWindows(t *testing.T) {
	root := LibraryVirtualRoot
	mixed := strings.ToLower(root)
	if mixed == root {
		mixed = strings.ToUpper(root)
	}
	require.True(t, libraryroot.IsUnderLibraryVirtualRoot(mixed, root))
	require.True(t, libraryroot.IsUnderLibraryVirtualRoot(filepath.Join(mixed, "Child"), root))
}

func TestLibraryVirtualRootContainmentRecognizesExtendedDrivePath(t *testing.T) {
	root := LibraryVirtualRoot
	extended := `\\?\` + root
	require.True(t, libraryroot.IsUnderLibraryVirtualRoot(extended, root))
	require.True(t, libraryroot.IsUnderLibraryVirtualRoot(extended+`\child`, root))
	require.False(t, libraryroot.IsUnderLibraryVirtualRoot(extended+"-sibling", root))
}
