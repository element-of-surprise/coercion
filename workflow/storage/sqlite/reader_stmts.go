package sqlite

import (
	"github.com/google/uuid"
	"github.com/gostdlib/db/safe"
	"github.com/gostdlib/db/sqlite/sqlitex"
)

// This file holds various SQL statements used by the sqlite package.

var fetchPlanByID = safe.NewSafe(`
SELECT
	id,
	group_id,
 	name,
	descr,
	meta,
	bypasschecks,
	prechecks,
	postchecks,
	contchecks,
	deferredchecks,
	deferredactions,
	blocks,
	state_status,
	state_start,
	state_end,
	submit_time,
	reason,
	runtime_update
FROM plans
WHERE id = $id`)

var fetchBlocksByID = safe.NewSafe(`
SELECT
	id,
	key,
	plan_id,
	name,
	descr,
	pos,
	entrancedelay,
	exitdelay,
	bypassifbypassed,
	bypasschecks,
	prechecks,
	postchecks,
	contchecks,
	deferredchecks,
	sequences,
	concurrency,
	toleratedfailures,
	state_status,
	state_start,
	state_end
FROM blocks
WHERE id = $id`)

var fetchChecksByID = safe.NewSafe(`
SELECT
	id,
	key,
	plan_id,
	actions,
	delay,
	state_status,
	state_start,
	state_end
FROM checks
where id = $id`)

var fetchSequencesByID = safe.NewSafe(`
SELECT
	id,
	key,
	plan_id,
	name,
	descr,
	actions,
	state_status,
	state_start,
	state_end
FROM sequences
where id = $id`)

var fetchDeferredActionsByID = safe.NewSafe(`
SELECT
	id,
	plan_id,
	batches,
	state_status,
	state_start,
	state_end
FROM deferredactions
WHERE id = $id`)

const fetchDeferBatchesByID = `
SELECT
	id,
	plan_id,
	deferredactions_id,
	pos,
	when_run,
	fail_element,
	name,
	descr,
	actions,
	state_status,
	state_start,
	state_end
FROM deferbatches
WHERE id`

const fetchActionsByID = `
SELECT
	id,
	key,
	plan_id,
	name,
	descr,
	plugin,
	timeout,
	retries,
	req,
	attempts,
	state_status,
	state_start,
	state_end
FROM actions
WHERE id`

func bindIDs(b *sqlitex.Builder, ids []uuid.UUID) *sqlitex.Builder {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id.String()
	}
	return b.In(args...)
}
