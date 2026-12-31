//go:build darwin

package procstats

import "syscall"

// Read returns RSS (bytes on macOS) and cumulative CPU seconds of the current process.
func Read() Info {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return Info{}
	}
	rss := int64(ru.Maxrss) // darwin reports bytes
	cpu := float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 + float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
	return Info{RSSBytes: rss, RSSMB: float64(rss) / (1024 * 1024), CPUSeconds: cpu}
}
