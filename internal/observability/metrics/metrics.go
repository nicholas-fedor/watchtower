package metrics

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

var metrics *Metrics

var metricsOnce sync.Once

// Metric holds data points from a Watchtower scan.
type Metric struct {
	// Containers lists the containers the scan updated, restarted, or failed
	// to update.
	Containers []ContainerOutcome `json:"containers,omitempty"`
	ScanCounts
}

// ScanCounts holds the container counts of one scan.
type ScanCounts struct {
	Scanned    int  `doc:"Containers scanned for updates."                                                                                                          json:"scanned"`
	Updated    int  `doc:"Containers updated."                                                                                                                      json:"updated"`
	Failed     int  `doc:"Containers whose update failed."                                                                                                          json:"failed"`
	Restarted  int  `doc:"Containers restarted because of a linked dependency."                                                                                     json:"restarted"`
	Skipped    int  `doc:"Containers skipped."                                                                                                                      json:"skipped"`
	Stale      int  `doc:"Containers with a newer image that were not updated. A container whose update failed or was skipped counts as failed or skipped instead." json:"stale"`
	ScanFailed bool `doc:"True when the scan ended in an error. The counts are then those the scan reached. Omitted otherwise."                                     json:"scan_failed,omitempty"`
}

// ContainerOutcome describes what a scan did to one container.
type ContainerOutcome struct {
	Name                string `doc:"Name of the container."                                                                             json:"name"`
	Image               string `doc:"Image reference of the container, such as nginx:latest."                                            json:"image"`
	ImageID             string `doc:"Local image config ID of the image the container ran before the scan."                              json:"image_id"`
	LatestImageID       string `doc:"Local image config ID of the newest image the scan found. Equal to image_id unless one is newer."   json:"latest_image_id"`
	State               string `doc:"What the scan did to the container."                                                                json:"state"                           enum:"Updated,Restarted,Failed"`
	Error               string `doc:"Why the update failed. Omitted for the other states."                                               json:"error,omitempty"`
	CurrentImageVersion string `doc:"OCI org.opencontainers.image.version of the image the container ran before the scan, when present." json:"current_image_version,omitempty"`
	LatestImageVersion  string `doc:"OCI org.opencontainers.image.version of the newest image, when present."                            json:"latest_image_version,omitempty"`
}

// Metrics handles processing and exposing scan metrics.
type Metrics struct {
	scanned            prometheus.Gauge   // Gauge for scanned containers.
	updated            prometheus.Gauge   // Gauge for updated containers.
	failed             prometheus.Gauge   // Gauge for failed containers.
	restarted          prometheus.Gauge   // Gauge for restarted containers.
	skipped            prometheus.Gauge   // Gauge for skipped containers.
	stale              prometheus.Gauge   // Gauge for stale containers.
	scannedTotal       prometheus.Counter // Counter for total scanned containers.
	updatedTotal       prometheus.Counter // Counter for total updated containers.
	failedTotal        prometheus.Counter // Counter for total failed containers.
	skippedTotal       prometheus.Counter // Counter for total skipped containers.
	restartedTotal     prometheus.Counter // Counter for total restarted containers.
	total              prometheus.Counter // Counter for total scans.
	skippedScans       prometheus.Counter // Counter for skipped scans.
	failedScans        prometheus.Counter // Counter for failed scans.
	dropped            prometheus.Counter // Counter for dropped metrics.
	imageBytes         prometheus.Gauge   // Gauge for Docker image usage bytes.
	imageReclaimable   prometheus.Gauge   // Gauge for reclaimable Docker image bytes.
	diskSpaceMaxBytes  prometheus.Gauge   // Gauge for the configured image-usage maximum.
	diskSpaceWarnBytes prometheus.Gauge   // Gauge for the configured image-usage warning threshold.
	//nolint:containedctx
	ctx          context.Context    // Context for cancellation.
	channel      chan *Metric       // Channel for queuing metrics.
	stopCh       chan struct{}      // Channel for shutdown signaling.
	cancel       context.CancelFunc // Cancel function for the context.
	history      []HistoryEntry     // Ring buffer of scan history.
	historyIdx   int                // Current write position in the ring buffer.
	historyMu    sync.RWMutex       // Protects history and historyIdx.
	shutdownOnce sync.Once          // Ensures shutdown is called only once.
}

// NewWithRegistry creates a new Metrics handler with a custom Prometheus registry.
//
// Parameters:
//   - registry: Prometheus registerer to use for metric registration.
//
// Returns:
//   - (*Metrics, error): Metrics handler with Prometheus metrics and goroutine, or an error if registration fails.
func NewWithRegistry(registry prometheus.Registerer) (*Metrics, error) {
	// channelBufferSize sets the metrics channel capacity.
	const channelBufferSize = 10

	// Create context for cancellation

	ctx, cancel := context.WithCancel(context.Background())

	// Initialize metrics with Prometheus gauges and counters.
	metrics := &Metrics{
		scanned: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_containers_scanned",
			Help: "Number of containers scanned for changes by watchtower during the last scan",
		}),
		updated: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_containers_updated",
			Help: "Number of containers updated by watchtower during the last scan",
		}),
		failed: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_containers_failed",
			Help: "Number of containers where update failed during the last scan",
		}),
		restarted: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_containers_restarted",
			Help: "Number of containers restarted due to linked dependencies during the last scan",
		}),
		skipped: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_containers_skipped",
			Help: "Number of containers skipped during the last scan",
		}),
		stale: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_containers_stale",
			Help: "Number of containers with a newer image that were not updated during the last scan",
		}),
		scannedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_containers_scanned_total",
			Help: "Total number of containers scanned for changes since watchtower started",
		}),
		updatedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_containers_updated_total",
			Help: "Total number of containers updated since watchtower started",
		}),
		failedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_containers_failed_total",
			Help: "Total number of containers where update failed since watchtower started",
		}),
		skippedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_containers_skipped_total",
			Help: "Total number of containers skipped since watchtower started",
		}),
		restartedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_containers_restarted_total",
			Help: "Total number of containers restarted due to linked dependencies",
		}),
		total: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_scans_total",
			Help: "Number of scans since the watchtower started",
		}),
		skippedScans: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_scans_skipped_total",
			Help: "Number of skipped scans since watchtower started",
		}),
		failedScans: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_scans_failed_total",
			Help: "Number of scans that ended in an error since watchtower started",
		}),
		dropped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "watchtower_metrics_dropped_total",
			Help: "Number of metrics dropped due to full channel",
		}),
		imageBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_docker_images_bytes",
			Help: "Docker image storage usage in bytes reported by the last disk-space check",
		}),
		imageReclaimable: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_docker_images_reclaimable_bytes",
			Help: "Reclaimable Docker image storage in bytes reported by the last disk-space check",
		}),
		diskSpaceMaxBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_disk_space_max_bytes",
			Help: "Configured Docker image-usage maximum in bytes (0 if unset)",
		}),
		diskSpaceWarnBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "watchtower_disk_space_warn_bytes",
			Help: "Configured Docker image-usage warning threshold in bytes (0 if unset)",
		}),
		channel: make(chan *Metric, channelBufferSize),
		stopCh:  make(chan struct{}),
		ctx:     ctx,
		cancel:  cancel,
	}

	// Register the metrics with the provided registry. A collector the registry
	// already holds is reused, so updates reach the collector it exposes.
	gauges := []*prometheus.Gauge{
		&metrics.scanned,
		&metrics.updated,
		&metrics.failed,
		&metrics.restarted,
		&metrics.skipped,
		&metrics.stale,
		&metrics.imageBytes,
		&metrics.imageReclaimable,
		&metrics.diskSpaceMaxBytes,
		&metrics.diskSpaceWarnBytes,
	}

	for _, gauge := range gauges {
		registered, err := registerCollector(registry, *gauge)
		if err != nil {
			cancel()

			return nil, err
		}

		*gauge = registered
	}

	counters := []*prometheus.Counter{
		&metrics.scannedTotal,
		&metrics.updatedTotal,
		&metrics.failedTotal,
		&metrics.skippedTotal,
		&metrics.restartedTotal,
		&metrics.total,
		&metrics.skippedScans,
		&metrics.failedScans,
		&metrics.dropped,
	}

	for _, counter := range counters {
		registered, err := registerCollector(registry, *counter)
		if err != nil {
			cancel()

			return nil, err
		}

		*counter = registered
	}

	// Start goroutine to process metrics.
	go metrics.HandleUpdate()

	return metrics, nil
}

// registerCollector registers collector with registry.
//
// When the registry already holds a collector with the same descriptor and of
// the same type, that collector is returned instead, so updates reach the one
// the registry exposes.
//
// Parameters:
//   - registry: Prometheus registerer to register with.
//   - collector: Collector to register.
//
// Returns:
//   - Collector: The registered collector, or the one the registry already holds.
//   - error: Non-nil when registration fails and no collector can be reused.
func registerCollector[Collector prometheus.Collector](
	registry prometheus.Registerer,
	collector Collector,
) (Collector, error) {
	err := registry.Register(collector)
	if err == nil {
		return collector, nil
	}

	if already, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); ok {
		if existing, ok := already.ExistingCollector.(Collector); ok {
			return existing, nil
		}
	}

	return collector, fmt.Errorf("failed to register metric: %w", err)
}

// Register attempts to enqueue a metric for processing.
// If the channel is full, the metric is dropped and the dropped counter is incremented.
// A nil metric is ignored.
//
// Parameters:
//   - metric: Metric to register.
func (m *Metrics) Register(metric *Metric) {
	if metric == nil {
		return
	}

	select {
	case m.channel <- metric:
		// Metric sent successfully
	default:
		// Channel is full, drop the metric
		m.dropped.Inc()
	}
}

// Default initializes or returns the singleton Metrics handler.
// It panics on registration failure, such as duplicate registration against the default registry.
//
// Returns:
//   - *Metrics: Metrics handler with Prometheus metrics and goroutine.
func Default() *Metrics {
	metricsOnce.Do(func() {
		var err error

		metrics, err = NewWithRegistry(prometheus.DefaultRegisterer)
		if err != nil {
			panic(err)
		}
	})

	return metrics
}

// RegisterScan enqueues a scan metric using the default handler.
//
// Parameters:
//   - metric: Metric to register.
func (m *Metrics) RegisterScan(metric *Metric) {
	m.Register(metric)
}

// RegisterSkippedScan counts a scan that the scheduler skipped because another
// update was still running.
//
// An HTTP API update request turned away for the same reason never started a
// scan, so it is not counted. A skipped scan scanned nothing, so it leaves the
// last-scan gauges, the scan history, and the scan total unchanged. It is safe
// to call concurrently.
func (m *Metrics) RegisterSkippedScan() {
	m.skippedScans.Inc()
}

// RecordImageDiskUsage updates Docker image-usage gauges on the default handler.
//
// It is a no-op when metrics have not been initialized.
//
// Parameters:
//   - totalSize: Bytes used by Docker images.
//   - reclaimable: Bytes that unused images could free.
//   - maxBytes: Configured block threshold in bytes, or 0 if unset.
//   - warnBytes: Configured warning threshold in bytes, or 0 if unset.
func RecordImageDiskUsage(totalSize, reclaimable, maxBytes, warnBytes int64) {
	if metrics == nil {
		return
	}

	metrics.SetImageDiskUsage(totalSize, reclaimable, maxBytes, warnBytes)
}

// SetImageDiskUsage updates Docker image-usage gauges.
//
// Parameters:
//   - totalSize: Bytes used by Docker images.
//   - reclaimable: Bytes that unused images could free.
//   - maxBytes: Configured block threshold in bytes, or 0 if unset.
//   - warnBytes: Configured warning threshold in bytes, or 0 if unset.
func (m *Metrics) SetImageDiskUsage(totalSize, reclaimable, maxBytes, warnBytes int64) {
	if m == nil || m.imageBytes == nil {
		return
	}

	m.imageBytes.Set(float64(totalSize))
	m.imageReclaimable.Set(float64(reclaimable))
	m.diskSpaceMaxBytes.Set(float64(maxBytes))
	m.diskSpaceWarnBytes.Set(float64(warnBytes))
}

// Shutdown gracefully stops the metrics processing goroutine.
// It closes the stopCh channel and cancels the context to signal the goroutine to exit.
// This method is idempotent and can be called multiple times safely.
func (m *Metrics) Shutdown() {
	m.shutdownOnce.Do(func() {
		close(m.stopCh)
		m.cancel()
	})
}

// GetLastScan returns a copy of the most recent scan's history entry, with its
// counts and the time the scan was recorded, or nil if no scan has completed
// yet. The returned copy is safe to modify by the caller without affecting the
// internal metrics state.
//
// Returns:
//   - *HistoryEntry: Copy of the last scan's entry, or nil.
func (m *Metrics) GetLastScan() *HistoryEntry {
	m.historyMu.RLock()
	defer m.historyMu.RUnlock()

	if len(m.history) == 0 {
		return nil
	}

	// The newest entry sits just before the next write position, which stays
	// at 0 until the buffer is full.
	last := m.history[(m.historyIdx+len(m.history)-1)%len(m.history)]
	last.Containers = slices.Clone(last.Containers)

	return &last
}

// historyBufferSize defines the maximum number of scan history entries
// retained in the in-memory ring buffer.
const historyBufferSize = 500

// HistoryEntry represents a single scan record in the history ring buffer.
type HistoryEntry struct {
	Timestamp time.Time `doc:"When the scan was recorded." json:"timestamp"`
	// Containers lists the containers the scan updated, restarted, or failed
	// to update.
	Containers []ContainerOutcome `doc:"The containers the scan updated, restarted, or failed to update. Omitted when it changed none." json:"containers,omitempty"`
	ScanCounts
}

// RecordHistory stores a scan result in the ring buffer.
// When the buffer is full, the oldest entry is overwritten.
func (m *Metrics) RecordHistory(metric *Metric) {
	m.historyMu.Lock()
	defer m.historyMu.Unlock()

	entry := HistoryEntry{
		Timestamp:  time.Now().UTC(),
		Containers: slices.Clone(metric.Containers),
		ScanCounts: metric.ScanCounts,
	}

	if len(m.history) < historyBufferSize {
		m.history = append(m.history, entry)
	} else {
		m.history[m.historyIdx] = entry
		m.historyIdx = (m.historyIdx + 1) % historyBufferSize
	}
}

// GetHistory returns a copy of the history entries, optionally filtered
// by since/until timestamps and limited to the most recent N entries.
// The returned slice is sorted by timestamp in ascending order.
func (m *Metrics) GetHistory(since, until *time.Time, limit int) []HistoryEntry {
	m.historyMu.RLock()
	defer m.historyMu.RUnlock()

	result := make([]HistoryEntry, 0, len(m.history))

	for _, entry := range m.history {
		if since != nil && entry.Timestamp.Before(*since) {
			continue
		}

		if until != nil && entry.Timestamp.After(*until) {
			continue
		}

		result = append(result, entry)
	}

	slices.SortFunc(result, func(a, b HistoryEntry) int {
		return a.Timestamp.Compare(b.Timestamp)
	})

	if limit > 0 && limit < len(result) {
		result = result[len(result)-limit:]
	}

	for i := range result {
		result[i].Containers = slices.Clone(result[i].Containers)
	}

	return result
}

// HandleUpdate processes metrics from the channel.
func (m *Metrics) HandleUpdate() {
	for {
		select {
		case change, ok := <-m.channel:
			if !ok {
				// Channel closed: exit handler.
				return
			}

			// Update metrics with scan results. A failed scan still counts as a
			// scan, with the counts it reached.
			m.total.Inc()

			if change.ScanFailed {
				m.failedScans.Inc()
			}

			m.scanned.Set(float64(change.Scanned))
			m.updated.Set(float64(change.Updated))
			m.failed.Set(float64(change.Failed))
			m.restarted.Set(float64(change.Restarted))
			m.skipped.Set(float64(change.Skipped))
			m.stale.Set(float64(change.Stale))

			// The gauges describe the last scan alone. The counters keep
			// the outcomes of every scan, whichever containers it checked.
			m.scannedTotal.Add(float64(change.Scanned))
			m.updatedTotal.Add(float64(change.Updated))
			m.failedTotal.Add(float64(change.Failed))
			m.skippedTotal.Add(float64(change.Skipped))
			m.restartedTotal.Add(float64(change.Restarted))

			m.RecordHistory(change)
		case <-m.stopCh:
			return
		case <-m.ctx.Done():
			return
		}
	}
}
