//go:build !linux

package core

import "context"

func FadviseDontNeed(string)             {}
func DisableBinaryReadahead()            {}
func ReclaimCgroupPageCache(bool) bool   { return false }
func TrimSelfReadOnlyMappings()          {}
func DropPageCacheFast(string)           {}
func DropPageCacheDeep(string)           {}
func StartPageCacheJanitor(context.Context, string) {}
