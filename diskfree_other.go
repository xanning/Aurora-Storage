//go:build !linux

package main

func freeBytes(path string) int64 {
	return 1 << 50
}
