package metrics

import (
	"database/sql"

	"github.com/prometheus/client_golang/prometheus"
)

// DBStatsCollector exposes *sql.DB.Stats() as Prometheus gauges. Pulled
// fresh per scrape (no background goroutine, no allocations between scrapes).
type DBStatsCollector struct {
	dbs map[string]*sql.DB

	openConns *prometheus.Desc
	inUse     *prometheus.Desc
	idle      *prometheus.Desc
	waitCount *prometheus.Desc
	waitDur   *prometheus.Desc
	maxOpen   *prometheus.Desc
}

// NewDBStatsCollector builds a collector for a name→*sql.DB map.
// Suggested names: "core", "translations", "tafsirs", "audio", "resources".
func NewDBStatsCollector(dbs map[string]*sql.DB) *DBStatsCollector {
	return &DBStatsCollector{
		dbs:       dbs,
		openConns: prometheus.NewDesc("quran_api_db_open_connections", "Open SQLite connections.", []string{"db"}, nil),
		inUse:     prometheus.NewDesc("quran_api_db_in_use_connections", "In-use SQLite connections.", []string{"db"}, nil),
		idle:      prometheus.NewDesc("quran_api_db_idle_connections", "Idle SQLite connections.", []string{"db"}, nil),
		waitCount: prometheus.NewDesc("quran_api_db_wait_count_total", "Total connection wait events.", []string{"db"}, nil),
		waitDur:   prometheus.NewDesc("quran_api_db_wait_seconds_total", "Total seconds blocked waiting for a connection.", []string{"db"}, nil),
		maxOpen:   prometheus.NewDesc("quran_api_db_max_open_connections", "Configured max open connections.", []string{"db"}, nil),
	}
}

func (c *DBStatsCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.openConns
	ch <- c.inUse
	ch <- c.idle
	ch <- c.waitCount
	ch <- c.waitDur
	ch <- c.maxOpen
}

func (c *DBStatsCollector) Collect(ch chan<- prometheus.Metric) {
	for name, db := range c.dbs {
		s := db.Stats()
		ch <- prometheus.MustNewConstMetric(c.openConns, prometheus.GaugeValue, float64(s.OpenConnections), name)
		ch <- prometheus.MustNewConstMetric(c.inUse, prometheus.GaugeValue, float64(s.InUse), name)
		ch <- prometheus.MustNewConstMetric(c.idle, prometheus.GaugeValue, float64(s.Idle), name)
		ch <- prometheus.MustNewConstMetric(c.waitCount, prometheus.CounterValue, float64(s.WaitCount), name)
		ch <- prometheus.MustNewConstMetric(c.waitDur, prometheus.CounterValue, s.WaitDuration.Seconds(), name)
		ch <- prometheus.MustNewConstMetric(c.maxOpen, prometheus.GaugeValue, float64(s.MaxOpenConnections), name)
	}
}
