// Modified by Norca contributors: benchmarks of many series and of the files.

package tstorage

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkStorage_InsertRows(b *testing.B) {
	storage, err := NewStorage()
	require.NoError(b, err)
	b.ResetTimer()
	for i := 1; i < b.N; i++ {
		storage.InsertRows([]Row{
			{Metric: "metric1", DataPoint: DataPoint{Timestamp: int64(i), Value: 0.1}},
		})
	}
}

// Select data points among a thousand data in memory
func BenchmarkStorage_SelectAmongThousandPoints(b *testing.B) {
	storage, err := NewStorage()
	require.NoError(b, err)
	for i := 1; i < 1000; i++ {
		storage.InsertRows([]Row{
			{Metric: "metric1", DataPoint: DataPoint{Timestamp: int64(i), Value: 0.1}},
		})
	}
	b.ResetTimer()
	for i := 1; i < b.N; i++ {
		_, _ = storage.Select("metric1", nil, 10, 100)
	}
}

// Select data points among a million data in memory
func BenchmarkStorage_SelectAmongMillionPoints(b *testing.B) {
	storage, err := NewStorage()
	require.NoError(b, err)
	for i := 1; i < 1000000; i++ {
		storage.InsertRows([]Row{
			{Metric: "metric1", DataPoint: DataPoint{Timestamp: int64(i), Value: 0.1}},
		})
	}
	b.ResetTimer()
	for i := 1; i < b.N; i++ {
		_, _ = storage.Select("metric1", nil, 10, 100)
	}
}

// benchmarkRows are one point for each of n series.
func benchmarkRows(n int) []Row {
	labels := []Label{{Name: "ns", Value: "default"}, {Name: "job", Value: "web"}, {Name: "group", Value: "api"}}
	rows := make([]Row, n)
	for i := range rows {
		rows[i] = Row{Metric: fmt.Sprintf("metric%d", i), Labels: labels}
	}
	return rows
}

// Insert a point of each of 50,000 series, with the write-ahead log.
func BenchmarkStorage_InsertManySeries(b *testing.B) {
	storage, err := NewStorage(WithDataPath(b.TempDir()), WithTimestampPrecision(Seconds))
	require.NoError(b, err)
	rows := benchmarkRows(50000)
	b.ReportAllocs()
	for ts := int64(1); b.Loop(); ts++ {
		for i := range rows {
			rows[i].DataPoint = DataPoint{Timestamp: ts, Value: float64(ts) * 0.1}
		}
		require.NoError(b, storage.InsertRows(rows))
	}
	require.NoError(b, storage.Close())
}

// Select the points of one of 2,000 series from ten partitions on disk.
func BenchmarkStorage_SelectFromDisk(b *testing.B) {
	db, err := NewStorage(WithDataPath(b.TempDir()), WithTimestampPrecision(Seconds))
	require.NoError(b, err)
	rows := benchmarkRows(2000)
	for ts := int64(30); ts < 12*3600; ts += 30 {
		for i := range rows {
			rows[i].DataPoint = DataPoint{Timestamp: ts, Value: float64(ts) * 0.1}
		}
		require.NoError(b, db.InsertRows(rows))
	}
	require.NoError(b, db.(*storage).flush())
	b.ReportAllocs()
	for b.Loop() {
		_, err := db.Select("metric1000", rows[0].Labels, 0, 10*3600)
		require.NoError(b, err)
	}
	require.NoError(b, db.Close())
}
