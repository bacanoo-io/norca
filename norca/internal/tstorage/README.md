# tstorage [![Go Reference](https://pkg.go.dev/badge/mod/github.com/nakabonne/tstorage.svg)](https://pkg.go.dev/mod/github.com/nakabonne/tstorage)

`tstorage` is a lightweight local on-disk storage engine for time-series data with a straightforward API.
Especially ingestion is massively optimized as it provides goroutine safe capabilities of write into and read from TSDB that partitions data points by time.

## Motivation
I'm working on a couple of tools that handle a tremendous amount of time-series data, such as [Ali](https://github.com/nakabonne/ali) and [Gosivy](https://github.com/nakabonne/gosivy).
Especially Ali, I had been facing a problem of increasing heap consumption over time as it's a load testing tool that aims to perform real-time analysis.
I little poked around a fast TSDB library that offers simple APIs but eventually nothing works as well as I'd like, that's why I settled on writing this package myself.

To see how much `tstorage` has helped improve Ali's performance, see the release notes [here](https://github.com/nakabonne/ali/releases/tag/v0.7.0).

## Usage
By default, `tstorage.Storage` works as an in-memory database.
The below example illustrates how to insert a row into the memory and immediately select it.

```go
package main

import (
	"fmt"

	"github.com/nakabonne/tstorage"
)

func main() {
	storage, _ := tstorage.NewStorage(
		tstorage.WithTimestampPrecision(tstorage.Seconds),
	)
	defer storage.Close()

	_ = storage.InsertRows([]tstorage.Row{
		{
			Metric: "metric1",
			DataPoint: tstorage.DataPoint{Timestamp: 1600000000, Value: 0.1},
		},
	})
	points, _ := storage.Select("metric1", nil, 1600000000, 1600000001)
	for _, p := range points {
		fmt.Printf("timestamp: %v, value: %v\n", p.Timestamp, p.Value)
		// => timestamp: 1600000000, value: 0.1
	}
}
```

### Using disk
To make time-series data persistent on disk, specify the path to directory that stores time-series data through [WithDataPath](https://pkg.go.dev/github.com/nakabonne/tstorage#WithDataPath) option.

```go
storage, _ := tstorage.NewStorage(
	tstorage.WithDataPath("./data"),
)
defer storage.Close()
```

### Labeled metrics
In tstorage, you can identify a metric with combination of metric name and optional labels.
Here is an example of insertion a labeled metric to the disk.

```go
metric := "mem_alloc_bytes"
labels := []tstorage.Label{
	{Name: "host", Value: "host-1"},
}

_ = storage.InsertRows([]tstorage.Row{
	{
		Metric:    metric,
		Labels:    labels,
		DataPoint: tstorage.DataPoint{Timestamp: 1600000000, Value: 0.1},
	},
})
points, _ := storage.Select(metric, labels, 1600000000, 1600000001)
```

For more examples see [the documentation](https://pkg.go.dev/github.com/nakabonne/tstorage#pkg-examples).

## Internal
Time-series database has specific characteristics in its workload.
In terms of write operations, a time-series database has to ingest a tremendous amount of data points ordered by time.
Time-series data is immutable, mostly an append-only workload with delete operations performed in batches on less recent data.
In terms of read operations, in most cases, we want to retrieve multiple data points by specifying its time range, also, most recent first: query the recent data in real-time.
Besides, time-series data is already indexed in time order.

Based on these characteristics, `tstorage` adopts a linear data model structure that partitions data points by time, totally different from the B-trees or LSM trees based storage engines.
Each partition acts as a fully independent database containing all data points for its time range.


```
  │                 │
Read              Write
  │                 │
  │                 V
  │      ┌───────────────────┐
  ├─────>   Memory Partition   [1600009200, 1600012800)
  │      └───────────────────┘
  │                 │
  │                 V
  │      ┌───────────────────┐
  ├─────>   Memory Partition   [1600005600, 1600009200)
  │      └───────────────────┘
  │
  │      ┌───────────────────┐
  └─────>   Disk Partition     [1600002000, 1600005600)
         └───────────────────┘
```

A partition is a fixed window of the time: it starts at a multiple of the partition duration, so a point belongs to one partition whatever else is stored.

This part of the package was written anew by the Norca contributors; the encoding of the points, the labels and the options are those of tstorage.

### Memory partitions
The two newest partitions take rows and are in memory. An older row is dropped. The points are values in chunks, 16 bytes each. A point that comes out of order is sorted in when the series is read.

### Write-ahead log
Each partition in memory has one segment of the write-ahead log, a file named after the partition. It holds records with a length and a CRC32C. A record is a batch of rows of one time; the name of a series is written once in a segment and gets a number.

A record that is cut or damaged ends the reading of that segment, with a warning in the log. A write that fails does not stop the storage: the rows are in memory, and the next batch cuts the file to its last whole record and writes what is missing.

The log is synced to the disk once a minute, and by `Close`: a process that is killed loses at most what is in the buffer (`WithWALBufferedSize`), a power loss at most the rows of the last minute. Inserts go on during a sync.

### Disk partitions
A partition that takes no rows any more is written to a file, and then its segment is removed:

```
$ ls ./data
1599998400_1600002000.window
1600002000_1600005600.window
1600005600_1600009200.wal
1600009200_1600012800.wal
```

The file is written under another name (`.tmp`), synced and renamed, so there is a whole file or none. When that fails, the partition stays in memory and in the log, and the storage tries again every minute.

A file has a block of compressed points for each series, an index sorted by the names, and a footer; each part has a CRC32C. Only the first name of every 64 series stays in memory. A read reads the page of the index and the block of its series.

A file whose footer or index is damaged is renamed to `*.damaged`, with a warning; the storage opens without it. It is removed after the retention, or earlier for the disk cap.

`Close` leaves the points of the memory partitions in the log. Without a log, or when it cannot be written, it writes them to files, and the next start reads the newest two back into memory. A file and a segment of one partition carry a generation, which tells whether the points of the segment are in the file already.

Only the newest two partitions take rows, so one row from the future, written while the clock was wrong, does no harm, but rows for two partitions of the future close that of the present. `SetBack` opens it again. When it is on disk by then, its new points are in memory and in the log, and are joined with those of the file when the partition is written again.

## More
Want to know more details on tstorage internal? If so see the blog post: [Write a time-series database engine from scratch](https://nakabonne.dev/posts/write-tsdb-from-scratch).

## Acknowledgements
This package is implemented based on tons of existing ideas. What I especially got inspired by are:
- https://misfra.me/state-of-the-state-part-iii
- https://fabxc.org/tsdb
- https://questdb.io/blog/2020/11/26/why-timeseries-data
- https://akumuli.org/akumuli/2017/04/29/nbplustree
- https://github.com/VictoriaMetrics/VictoriaMetrics

A big "thank you!" goes out to all of them.
