// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package diskcache

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// switch to next file remembered in .pos file.
func (c *DiskCache) loadUnfinishedFile() error {
	if _, err := os.Stat(c.pos.fname); err != nil {
		return nil // .pos file not exist
	}

	pos, err := posFromFile(c.pos.fname)
	if err != nil {
		return NewCacheError(OpPos, err, "failed_to_load_position_file").
			WithPath(c.path).WithFile(c.pos.fname)
	}

	if pos == nil {
		return nil
	}

	// Only the head of this queue can have a partially consumed batch.
	if len(c.dataFiles) == 0 || string(pos.Name) != c.dataFiles[0] {
		return c.pos.reset()
	}

	if err := c.openReadFile(c.dataFiles[0], pos.Seek); err != nil {
		return err
	}
	c.pos.Name = pos.Name
	c.pos.Seek = pos.Seek
	return nil
}

func (c *DiskCache) openReadFile(name string, offset int64) error {
	fd, err := os.OpenFile(name, os.O_RDONLY, c.filePerms)
	if err != nil {
		return WrapFileOperationError(OpOpen, err, c.path, name).
			WithDetails(fmt.Sprintf("failed_to_open_read_file: seek=%d", offset))
	}

	if offset != 0 {
		if _, err := fd.Seek(offset, io.SeekStart); err != nil {
			_ = fd.Close()
			return WrapFileOperationError(OpSeek, err, c.path, name).
				WithDetails(fmt.Sprintf("failed_to_seek_to_position: seek=%d", offset))
		}
	}

	c.rfd = fd
	c.curReadfile = name
	return nil
}

// open next read file.
func (c *DiskCache) doSwitchNextFile() error {
	c.rwlock.Lock()
	defer c.rwlock.Unlock()

	// clear .pos: prepare for new .pos for next new file.
	if !c.noPos {
		if err := c.pos.reset(); err != nil {
			return NewCacheError(OpSwitch, err, "failed_to_reset_position_for_switch").
				WithPath(c.path)
		}
	}

	if len(c.dataFiles) == 0 {
		return nil
	}

	if err := c.openReadFile(c.dataFiles[0], 0); err != nil {
		return err
	}

	if fi, err := c.rfd.Stat(); err != nil {
		return WrapFileOperationError(OpStat, err, c.path, c.curReadfile).
			WithDetails("failed_to_stat_read_file")
	} else {
		c.curReadSize = fi.Size()
	}

	if !c.noPos {
		c.pos.Name = []byte(c.curReadfile)
		c.pos.Seek = 0
		if err := c.pos.doDumpFile(); err != nil {
			return NewCacheError(OpSwitch, err, "failed_to_dump_position_after_switch").
				WithPath(c.path).WithFile(c.curReadfile)
		}

		posUpdatedVec.WithLabelValues("switch", c.path).Inc()
	}

	return nil
}

// open write file.
func (c *DiskCache) openWriteFile() error {
	if fi, err := os.Stat(c.curWriteFile); err == nil { // file exists
		if fi.IsDir() {
			return NewCacheError(OpCreate, errors.New("data file should not be dir"), "").
				WithPath(c.path).WithFile(c.curWriteFile)
		}

		c.curBatchSize = fi.Size()
	} else {
		// file not exists
		c.curBatchSize = 0
	}

	// write append fd, always write to the same-name file
	wfd, err := os.OpenFile(c.curWriteFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, c.filePerms)
	if err != nil {
		return WrapFileOperationError(OpCreate, err, c.path, c.curWriteFile).
			WithDetails("failed_to_open_write_file")
	}

	c.wfdLastWrite = time.Now()
	c.wfd = wfd
	return nil
}
