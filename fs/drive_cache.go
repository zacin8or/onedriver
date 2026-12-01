package fs

import (
	"sync"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
)

// driveCacheTTL is how long drive/quota info is considered fresh. File
// managers call statfs very frequently (often on their UI thread), and each
// uncached call is a full round trip to the Graph API.
const driveCacheTTL = 60 * time.Second

// driveCache caches the result of graph.GetDrive for StatFs.
type driveCache struct {
	mu         sync.Mutex
	drive      graph.Drive
	fetched    time.Time
	valid      bool
	refreshing bool
}

// get returns cached drive info. Only the very first call blocks on the
// network; afterwards stale data is returned immediately while a single
// background refresh runs.
func (c *driveCache) get(auth *graph.Auth) (graph.Drive, error) {
	c.mu.Lock()
	if c.valid {
		drive := c.drive
		if time.Since(c.fetched) > driveCacheTTL && !c.refreshing {
			c.refreshing = true
			go c.refresh(auth)
		}
		c.mu.Unlock()
		return drive, nil
	}
	c.mu.Unlock()

	drive, err := graph.GetDrive(auth)
	if err != nil {
		return drive, err
	}
	c.mu.Lock()
	c.drive, c.fetched, c.valid = drive, time.Now(), true
	c.mu.Unlock()
	return drive, nil
}

func (c *driveCache) refresh(auth *graph.Auth) {
	drive, err := graph.GetDrive(auth)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshing = false
	if err != nil {
		log.Debug().Err(err).Msg("Could not refresh drive quota info, serving cached value.")
		return
	}
	c.drive, c.fetched = drive, time.Now()
}
