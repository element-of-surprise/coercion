package sqlite

import (
	"fmt"
	"reflect"
	"time"

	"github.com/gostdlib/base/context"

	"github.com/element-of-surprise/coercion/internal/pluginjson"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/errors"
	"github.com/go-json-experiment/json"
	"github.com/google/uuid"
	"github.com/gostdlib/db/sqlite"
	"github.com/gostdlib/db/sqlite/sqlitex"
)

// fieldToActions converts the "actions" field in a sqlite row to a list of workflow.Actions.
func (r reader) fieldToActions(ctx context.Context, conn *sqlite.Conn, stmt *sqlite.Stmt) ([]*workflow.Action, error) {
	ids, err := fieldToIDs(ctx, "actions", stmt)
	if err != nil {
		return nil, fmt.Errorf("couldn't read action ids: %w", err)
	}

	actions, err := r.fetchActionsByIDs(ctx, conn, ids)
	if err != nil {
		return nil, fmt.Errorf("couldn't fetch actions by ids: %w", err)
	}
	return actions, nil
}

// fetchActionsByIDs fetches a list of actions by their IDs.
func (r reader) fetchActionsByIDs(ctx context.Context, conn *sqlite.Conn, ids []uuid.UUID) ([]*workflow.Action, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	actions := make([]*workflow.Action, 0, len(ids))

	query, args, err := bindIDs(sqlitex.NewBuilder().Add(fetchActionsByID), ids).Add(" ORDER BY pos ASC").Build()
	if err != nil {
		return nil, fmt.Errorf("couldn't build the actions query: %w", err)
	}

	err = sqlitex.Execute(
		conn,
		query,
		&sqlitex.ExecOptions{
			Args: args,
			ResultFunc: func(stmt *sqlite.Stmt) error {
				a, err := r.actionRowToAction(ctx, stmt)
				if err != nil {
					return fmt.Errorf("couldn't convert row to action: %w", err)
				}
				actions = append(actions, a)
				return nil
			},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("couldn't fetch actions by ids: %w", err)
	}
	// One row comes back per distinct ID, so a listed ID that is missing or repeated leaves the counts unequal.
	if len(actions) != len(ids) {
		found := make(map[uuid.UUID]bool, len(actions))
		for _, a := range actions {
			found[a.ID] = true
		}
		listed := make(map[uuid.UUID]bool, len(ids))
		for _, id := range ids {
			if !found[id] {
				return nil, errMissingRow(ctx, "Action", id)
			}
			if listed[id] {
				return nil, errors.ErrStorageInconsistent(ctx, fmt.Errorf("stored plan lists Action(%s) more than once", id))
			}
			listed[id] = true
		}
	}
	return actions, nil
}

// actionRowToAction converts a sqlite row to a workflow.Action.
func (r reader) actionRowToAction(ctx context.Context, stmt *sqlite.Stmt) (*workflow.Action, error) {
	var err error
	a := &workflow.Action{}

	a.ID, err = fieldToID(ctx, "id", stmt)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse action id: %w", err)
	}

	planID, err := fieldToID(ctx, "plan_id", stmt)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse action id: %w", err)
	}
	a.SetPlanID(planID)

	k := stmt.GetText("key")
	if k != "" {
		a.Key, err = fieldToID(ctx, "key", stmt)
		if err != nil {
			return nil, fmt.Errorf("couldn't parse action key: %w", err)
		}
	}
	a.Name = stmt.GetText("name")
	a.Descr = stmt.GetText("descr")
	a.Plugin = stmt.GetText("plugin")
	a.Timeout = time.Duration(stmt.GetInt64("timeout"))
	a.Retries = int(stmt.GetInt64("retries"))
	state, err := fieldToState(stmt)
	if err != nil {
		return nil, fmt.Errorf("actionRowToAction: %w", err)
	}
	a.State.Set(*state)

	plug := r.reg.Plugin(a.Plugin)
	if plug == nil {
		return nil, fmt.Errorf("couldn't find plugin %s", a.Plugin)
	}

	b := fieldToBytes("req", stmt)
	if len(b) > 0 {
		req := plug.Request()
		if req != nil {
			if reflect.TypeOf(req).Kind() != reflect.Pointer {
				if err := json.Unmarshal(b, &req, pluginjson.LegacyFormatTags()); err != nil {
					return nil, errUndecodable(ctx, "req", err)
				}
			} else {
				if err := json.Unmarshal(b, req, pluginjson.LegacyFormatTags()); err != nil {
					return nil, errUndecodable(ctx, "req", err)
				}
			}
			a.Req = req
		}
	}
	b = fieldToBytes("attempts", stmt)
	if len(b) > 0 {
		attempts, err := decodeAttempts(b, plug)
		if err != nil {
			return nil, errUndecodable(ctx, "attempts", err)
		}
		a.Attempts.Set(attempts)
	}
	return a, nil
}
