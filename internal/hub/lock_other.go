//go:build !unix

package hub

func lock(string) error { return nil }
