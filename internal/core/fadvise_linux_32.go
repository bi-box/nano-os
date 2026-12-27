//go:build linux && !amd64 && !arm64

package core

import "context"

// On 32-bit Linux architectures (e.g. Android ARMv7), SYS_FADVISE64 is absent
// (32-bit ARM uses arm_fadvise64_64 with different arg layout). Safe no-ops.
func FadviseDontNeed(string)                   {}
func DisableBinaryReadahead()                  {}
func ReclaimCgroupPageCache(bool) bool         { return false }
func TrimSelfReadOnlyMappings()                {}
func DropPageCacheFast(string)                 {}
func DropPageCacheDeep(string)                 {}
func StartPageCacheJanitor(context.Context, string) {}
