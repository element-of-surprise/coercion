package sqlite

import "github.com/gostdlib/db/safe"

var updatePlan = safe.NewSafe(`
UPDATE plans
SET
	reason = $reason,
	state_status = $state_status,
	state_start = $state_start,
	state_end = $state_end,
	runtime_update = $runtime_update
WHERE id = $id`)

var updateChecks = safe.NewSafe(`
UPDATE checks
SET
	state_status = $state_status,
	state_start = $state_start,
	state_end = $state_end
WHERE id = $id`)

var updateBlock = safe.NewSafe(`
UPDATE blocks
SET
	state_status = $state_status,
	state_start = $state_start,
	state_end = $state_end
WHERE id = $id`)

var updateSequence = safe.NewSafe(`
UPDATE sequences
SET
	state_status = $state_status,
	state_start = $state_start,
	state_end = $state_end
WHERE id = $id`)

var updateAction = safe.NewSafe(`
UPDATE actions
SET
	attempts = $attempts,
	state_status = $state_status,
	state_start = $state_start,
	state_end = $state_end
WHERE id = $id`)

var updateDeferredActions = safe.NewSafe(`
UPDATE deferredactions
SET
	state_status = $state_status,
	state_start = $state_start,
	state_end = $state_end
WHERE id = $id`)

var updateDeferBatch = safe.NewSafe(`
UPDATE deferbatches
SET
	state_status = $state_status,
	state_start = $state_start,
	state_end = $state_end
WHERE id = $id`)
