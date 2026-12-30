//go:build !unix && !windows

package projects

func pathVolumeIdentity(string) (string, bool) { return "", false }
