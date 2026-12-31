// Package procstats exposes lightweight self process statistics (RSS and CPU time)
// without external dependencies. Values are zero on platforms without support.
package procstats

// Info is a snapshot of the process resource usage.
type Info struct {
	RSSBytes   int64   `json:"rss_bytes"`
	RSSMB      float64 `json:"rss_mb"`
	CPUSeconds float64 `json:"cpu_seconds"`
}
