package sqlite

import (
	"fmt"

	"github.com/gostdlib/base/context"

	"github.com/element-of-surprise/coercion/workflow"
	"github.com/google/uuid"
	"github.com/gostdlib/db/sqlite"
	"github.com/gostdlib/db/sqlite/sqlitex"
)

// fieldToSequences converts the "sequences" field in a sqlite row to a list of workflow.Sequences.
func (p reader) fieldToSequences(ctx context.Context, conn *sqlite.Conn, stmt *sqlite.Stmt) ([]*workflow.Sequence, error) {
	ids, err := fieldToIDs(ctx, "sequences", stmt)
	if err != nil {
		return nil, fmt.Errorf("couldn't read plan sequence ids: %w", err)
	}

	sequences := make([]*workflow.Sequence, 0, len(ids))
	for _, id := range ids {
		sequence, err := p.fetchSequenceByID(ctx, conn, id)
		if err != nil {
			return nil, fmt.Errorf("couldn't fetch sequence(%s)by id: %w", id, err)
		}
		sequences = append(sequences, sequence)
	}
	return sequences, nil
}

// fetchSequenceByID fetches a sequence by its id.
func (p reader) fetchSequenceByID(ctx context.Context, conn *sqlite.Conn, id uuid.UUID) (*workflow.Sequence, error) {
	var sequence *workflow.Sequence
	do := func(conn *sqlite.Conn) (err error) {
		err = sqlitex.Execute(
			conn,
			fetchSequencesByID,
			&sqlitex.ExecOptions{
				Named: map[string]any{
					"$id": id.String(),
				},
				ResultFunc: func(stmt *sqlite.Stmt) error {
					sequence, err = p.sequenceRowToSequence(ctx, conn, stmt)
					if err != nil {
						return fmt.Errorf("couldn't convert row to sequence: %w", err)
					}
					return nil
				},
			},
		)
		if err != nil {
			return fmt.Errorf("couldn't fetch sequence by id: %w", err)
		}
		return nil
	}

	if err := do(conn); err != nil {
		return nil, fmt.Errorf("couldn't fetch sequence by id: %w", err)
	}
	if sequence == nil {
		return nil, errMissingRow(ctx, "Sequence", id)
	}
	return sequence, nil
}

// sequenceRowToSequence converts a sqlite row to a workflow.Sequence.
func (p reader) sequenceRowToSequence(ctx context.Context, conn *sqlite.Conn, stmt *sqlite.Stmt) (*workflow.Sequence, error) {
	var err error
	s := &workflow.Sequence{}
	s.ID, err = fieldToID(ctx, "id", stmt)
	if err != nil {
		return nil, fmt.Errorf("couldn't read block id: %w", err)
	}

	planID, err := fieldToID(ctx, "plan_id", stmt)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse action id: %w", err)
	}
	s.SetPlanID(planID)

	k := stmt.GetText("key")
	if k != "" {
		s.Key, err = fieldToID(ctx, "key", stmt)
		if err != nil {
			return nil, fmt.Errorf("couldn't parse sequence key: %w", err)
		}
	}
	s.Name = stmt.GetText("name")
	s.Descr = stmt.GetText("descr")
	state, err := fieldToState(stmt)
	if err != nil {
		return nil, fmt.Errorf("sequenceRowToSequence: %w", err)
	}
	s.State.Set(*state)
	s.Actions, err = p.fieldToActions(ctx, conn, stmt)
	if err != nil {
		return nil, fmt.Errorf("couldn't read sequence actions: %w", err)
	}

	return s, nil
}
