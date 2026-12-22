package sqlite

import (
	"github.com/element-of-surprise/coercion/internal/private"
	"github.com/element-of-surprise/coercion/workflow/errors"

	"github.com/gostdlib/base/concurrency/sync"
	"github.com/gostdlib/base/context"
	"github.com/gostdlib/db/sqlite/sqlitex"
)

// closer implements storage.Closer.
type closer struct {
	pool *sqlitex.Pool
	mu   *sync.RWMutex

	private.Storage
}

// Close closes the storage once in-flight reads and writes finish. Later reads and writes fail.
func (c *closer) Close(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	err := c.pool.Close()
	if err == nil {
		return err
	}
	return errors.E(ctx, errors.CatInternal, errors.TypeStorageClose, err)
}
