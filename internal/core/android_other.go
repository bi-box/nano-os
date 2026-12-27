//go:build !linux

package core

// IsAndroid always returns false on non-Linux operating systems.
func IsAndroid() bool { return false }

// InitAndroidDNS is a no-op on non-Linux operating systems.
func InitAndroidDNS() {}
