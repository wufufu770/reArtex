//go:build windows

package evidence

// lockIndexFile Windows 无 flock；进程内 blobIndexMu 仍生效。
func lockIndexFile(string) (func(), error) {
	return func() {}, nil
}
