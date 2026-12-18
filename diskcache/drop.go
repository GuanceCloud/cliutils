// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package diskcache

import (
	"errors"
	"io"
	"os"
)

const (
	reasonExceedCapacity     = "exceed-max-capacity"
	reasonBadDataFile        = "bad-data-file"
	reasonTooSmallReadBuffer = "too-small-read-buffer"
)

func (c *DiskCache) dropBatch(data []byte) error {
	// Put holds wlock. Take the reader lock before rwlock, as Get does.
	c.rlock.Lock()
	defer c.rlock.Unlock()

	c.rwlock.Lock()
	defer c.rwlock.Unlock()

	// A concurrent Get may have freed a batch while we waited.
	if len(c.dataFiles) == 0 || !c.IsFull(data) {
		return nil
	}

	fname := c.dataFiles[0]
	fi, err := os.Stat(fname)
	if err != nil {
		return WrapFileOperationError(OpStat, err, c.path, fname).
			WithDetails("failed_to_stat_file_during_drop")
	}

	// Windows requires closing the reader before removal. Keep its exact offset
	// in case removal fails, even when position dumps are disabled or delayed.
	reading := c.rfd != nil && c.curReadfile == fname
	var offset int64
	if reading {
		offset, err = c.rfd.Seek(0, io.SeekCurrent)
		if err != nil {
			return WrapFileOperationError(OpSeek, err, c.path, fname)
		}
		if err := c.rfd.Close(); err != nil {
			return WrapFileOperationError(OpClose, err, c.path, fname).
				WithDetails("failed_to_close_read_file_during_drop")
		}
		c.rfd = nil
	}

	if err := os.Remove(fname); err != nil {
		if reading {
			// A failed reopen must not mark this batch as consumed.
			c.curReadfile = ""
			err = errors.Join(err, c.openReadFile(fname, offset))
		}
		return WrapFileOperationError(OpRemove, err, c.path, fname).
			WithDetails("failed_to_remove_file_during_drop")
	}

	c.size.Add(-fi.Size())
	c.dataFiles = c.dataFiles[1:]
	droppedDataVec.WithLabelValues(c.path, reasonExceedCapacity).Observe(float64(fi.Size()))
	datafilesVec.WithLabelValues(c.path).Set(float64(len(c.dataFiles)))
	sizeVec.WithLabelValues(c.path).Sub(float64(fi.Size()))

	if c.curReadfile == fname {
		c.curReadfile = ""
		c.curReadSize = 0
		// Rotation can reuse this name immediately if the queue becomes empty.
		if !c.noPos {
			return c.pos.reset()
		}
	}
	return nil
}
