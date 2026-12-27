// Modified by Norca contributors: this file keeps the interface and the
// options; what they do is in files of its own (engine.go, window.go,
// segment.go, windowfile.go). Points are returned as values; Stats and
// RemoveOldestDiskPartition for the disk cap of the metrics store;
// SetRetention changes the retention at run time; the log takes warnings and
// the errors are counted.

package tstorage

import (
	"errors"
	"time"
)

var (
	ErrNoDataPoints = errors.New("no data points found")

	errClosed = errors.New("the storage is closed")
)

// TimestampPrecision represents precision of timestamps. See WithTimestampPrecision
type TimestampPrecision string

const (
	Nanoseconds  TimestampPrecision = "ns"
	Microseconds TimestampPrecision = "us"
	Milliseconds TimestampPrecision = "ms"
	Seconds      TimestampPrecision = "s"

	defaultPartitionDuration  = 1 * time.Hour
	defaultRetention          = 336 * time.Hour
	defaultTimestampPrecision = Nanoseconds
	defaultWALBufferedSize    = 4096
)

// Storage provides goroutine safe capabilities of insertion into and retrieval from the time-series storage.
type Storage interface {
	Reader
	// InsertRows ingests the given rows to the time-series storage.
	// If the timestamp is empty, it uses the machine's local timestamp in UTC.
	// The precision of timestamps is nanoseconds by default. It can be changed using WithTimestampPrecision.
	//
	// The newest two partitions take rows; a row older than them is dropped.
	// The rows are in memory when it returns, also when the write-ahead log
	// cannot be written: that is a warning in the log, not an error.
	InsertRows(rows []Row) error
	// SetBack tells the storage that no time after to has come yet: rows of
	// later partitions were written while the clock was wrong. They stay, but
	// the partition of to and the one before it take rows again. It reports
	// whether there were any.
	SetBack(to time.Time) bool
	// Close gracefully shutdowns: every row is on disk when it returns no error. The rows of the partitions that
	// take rows are in the write-ahead log, which the next start reads.
	Close() error
	// Stats returns the partitions and the disk use of the storage.
	Stats() Stats
	// RemoveOldestDiskPartition removes the oldest disk partition and
	// reports whether there was one. A damaged file, which was set aside,
	// goes before the partitions.
	RemoveOldestDiskPartition() (bool, error)
	// SetRetention changes the retention of the storage and of every disk
	// partition, and removes the partitions now past it. A longer retention
	// keeps what is still on disk longer; what was removed does not come
	// back.
	SetRetention(retention time.Duration) error
}

// Stats are the partitions and the disk use of a storage.
type Stats struct {
	// Partitions counts every partition, DiskPartitions those on disk.
	Partitions     int
	DiskPartitions int
	// DiskBytes is the size of the files of the disk partitions and of the
	// write-ahead log, and of the damaged files that were set aside.
	DiskBytes int64
	// MinTimestamp and MaxTimestamp are those of the stored points (0: none).
	MinTimestamp int64
	MaxTimestamp int64
}

// Reader provides reading access to time series data.
type Reader interface {
	// Select gives back a list of data points that matches a set of the given metric and
	// labels within the given start-end range, in the order of their times. Keep in mind that start is
	// inclusive, end is exclusive, and both must be Unix timestamp. ErrNoDataPoints will be returned if no
	// data points found. The points are copies.
	Select(metric string, labels []Label, start, end int64) (points []DataPoint, err error)
}

// Row includes a data point along with properties to identify a kind of metrics.
type Row struct {
	// The unique name of metric.
	// This field must be set.
	Metric string
	// An optional key-value properties to further detailed identification.
	Labels []Label
	// This field must be set.
	DataPoint
}

// DataPoint represents a data point, the smallest unit of time series data.
type DataPoint struct {
	// The actual value. This field must be set.
	Value float64
	// Unix timestamp.
	Timestamp int64
}

// Logger takes the warnings of the storage: a message and pairs of a name and
// a value. An hclog.Logger is one.
type Logger interface {
	Warn(msg string, args ...any)
}

type nopLogger struct{}

func (nopLogger) Warn(string, ...any) {}

// ErrorKind is a kind of error that the storage goes on after.
type ErrorKind string

const (
	// ErrorWAL is a write to the write-ahead log that failed.
	ErrorWAL ErrorKind = "wal"
	// ErrorFlush is a partition that could not be written to disk.
	ErrorFlush ErrorKind = "flush"
	// ErrorDamage is a file, or a part of one, that cannot be read.
	ErrorDamage ErrorKind = "damage"
	// ErrorRemove is a file that could not be removed.
	ErrorRemove ErrorKind = "remove"
)

// Option is an optional setting for NewStorage.
type Option func(*storage)

// WithDataPath specifies the path to directory that stores time-series data.
// Use this to make time-series data persistent on disk. One storage at a time may use a directory.
//
// Defaults to empty string which means no data will get persisted.
func WithDataPath(dataPath string) Option {
	return func(s *storage) {
		s.dir = dataPath
	}
}

// WithPartitionDuration specifies the timestamp range of partitions: a
// partition starts at a multiple of it.
//
// A partition is a chunk of time-series data with the timestamp range.
// It acts as a fully independent database containing all data
// points for its time range.
//
// Defaults to 1h
func WithPartitionDuration(duration time.Duration) Option {
	return func(s *storage) {
		s.partitionDuration = duration
	}
}

// WithRetention specifies when to remove old data.
// Data points will get automatically removed from the disk after a
// specified period of time after a disk partition was created.
// Defaults to 14d.
func WithRetention(retention time.Duration) Option {
	return func(s *storage) {
		s.retention.Store(int64(retention))
	}
}

// WithTimestampPrecision specifies the precision of timestamps to be used by all operations.
//
// Defaults to Nanoseconds
func WithTimestampPrecision(precision TimestampPrecision) Option {
	return func(s *storage) {
		s.precision = precision
	}
}

// WithLogger specifies the logger that takes the warnings.
//
// Defaults to a logger implementation that does nothing.
func WithLogger(logger Logger) Option {
	return func(s *storage) {
		s.errors.logger = logger
	}
}

// WithErrorCount specifies a function that is called for every error that the storage goes on after.
func WithErrorCount(count func(kind ErrorKind)) Option {
	return func(s *storage) {
		s.errors.count = count
	}
}

// WithWALBufferedSize specifies the buffered byte size before flushing a WAL file.
// The larger the size, the less frequently the file is written and more write performance at the expense of durability.
// Giving 0 means it writes to a file whenever data point comes in.
// Giving -1 disables using WAL: what is in memory is written to disk by Close, and lost without it.
//
// Defaults to 4096.
func WithWALBufferedSize(size int) Option {
	return func(s *storage) {
		s.walBufferedSize = size
	}
}
