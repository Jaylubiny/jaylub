//go:build !(linux || darwin || freebsd)

package dashboard

func diskFree(string) (free, total uint64, ok bool) { return 0, 0, false }
