package sqlite

import (
	"github.com/gostdlib/db/safe"
	"github.com/gostdlib/db/sqlite/sqlitex"
)

var deletePlanByID = safe.NewSafe(`DELETE FROM plans WHERE id = $id`)

var planChildTables = [...]string{
	"blocks",
	"checks",
	"sequences",
	"actions",
	"deferredactions",
	"deferbatches",
}

func deleteByPlanID(b *sqlitex.Builder, table string) *sqlitex.Builder {
	return b.Add("DELETE FROM ").Ident(table).Add(" WHERE plan_id = $plan_id")
}
