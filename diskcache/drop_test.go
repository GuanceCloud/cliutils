// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package diskcache

import (
	"bytes"
	"errors"
	T "testing"

	"github.com/GuanceCloud/cliutils/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDropBatch(t *T.T) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(Metrics()...)

	p := t.TempDir()
	capacity := int64(32 * 1024 * 1024)
	c, err := Open(WithPath(p),
		WithBatchSize(4*1024*1024),
		WithCapacity(capacity))
	assert.NoError(t, err)

	sample := bytes.Repeat([]byte("hello"), 7351)
	n := 0
	for {
		if err := c.Put(sample); err != nil {
			t.Error(err)
		}

		n++

		if int64(n*len(sample)) > capacity {
			assert.NoError(t, c.Rotate())    // shift the data file, and the c.size updated
			assert.NoError(t, c.Put(sample)) // make this write dropped
			break
		}
	}

	mfs, err := reg.Gather()
	assert.NoError(t, err)

	m := metrics.GetMetricOnLabels(mfs,
		"diskcache_dropped_data",
		c.path,
		reasonExceedCapacity)

	require.NotNil(t, m, "got metrics\n%s", metrics.MetricFamily2Text(mfs))

	assert.Equal(t,
		uint64(1),
		m.GetSummary().GetSampleCount(),
		"got metrics\n%s", metrics.MetricFamily2Text(mfs))

	t.Cleanup(func() {
		assert.NoError(t, c.Close())
		ResetMetrics()
	})
}

func TestDropDuringGet(t *T.T) {
	// Two batches [1, 2] and [3, 4] fill the cache, including their EOF markers.
	batchSize := int64(2 * (dataHeaderLen + 1))
	c, err := Open(WithPath(t.TempDir()), WithBatchSize(batchSize), WithCapacity(2*(batchSize+dataHeaderLen)))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, c.Close()) })

	for _, id := range []byte{1, 2, 3, 4} {
		require.NoError(t, c.Put([]byte{id}))
	}
	require.NoError(t, c.Get(nil))

	// Race the reader's rewind with eviction of its partially read batch.
	putDone := make(chan error, 1)
	retry := errors.New("retry")
	err = c.Get(func([]byte) error {
		go func() { putDone <- c.Put([]byte{5}) }()
		return retry
	})
	require.ErrorIs(t, err, retry)
	require.NoError(t, <-putDone)
	require.NoError(t, c.Put([]byte{6}))

	var got []byte
	read := func(data []byte) error {
		got = append(got, data...)
		return nil
	}
	require.NoError(t, c.Get(read)) // Read 3, then evict [3, 4].
	require.NoError(t, c.Put([]byte{7}))
	require.NoError(t, c.Rotate())
	for range 3 {
		require.NoError(t, c.Get(read))
	}
	require.Equal(t, []byte{3, 5, 6, 7}, got)
	require.ErrorIs(t, c.Get(nil), ErrNoData)
}

func TestDropResetsPositionBeforeReusingFilename(t *T.T) {
	dir := t.TempDir()
	c, err := Open(WithPath(dir), WithBatchSize(1), WithCapacity(2*dataHeaderLen+1), WithPosUpdate(0, 0))
	require.NoError(t, err)
	require.NoError(t, c.Put([]byte{1}))
	require.NoError(t, c.Get(nil))
	require.NoError(t, c.Put([]byte{2})) // Evict the only batch and reuse its name.
	require.NoError(t, c.Close())

	reopened, err := Open(WithPath(dir))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	require.NoError(t, reopened.Get(func(data []byte) error {
		assert.Equal(t, []byte{2}, data)
		return nil
	}))
}
