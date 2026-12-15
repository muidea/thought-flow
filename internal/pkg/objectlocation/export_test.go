package objectlocation

// SetLinkFileForTest replaces the internal hard-link primitive used by
// PublishFileExclusive and returns a cleanup callback that restores it.
func SetLinkFileForTest(fn func(string, string) error) func() {
	prev := linkFile
	linkFile = fn
	return func() {
		linkFile = prev
	}
}
