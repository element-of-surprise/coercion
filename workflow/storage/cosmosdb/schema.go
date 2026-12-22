package cosmosdb

import (
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/utils/isoduration"
	"github.com/google/uuid"
)

type plansEntry struct {
	PartitionKey string              `json:"partitionKey"`
	Swarm        string              `json:"swarm"`
	Type         workflow.ObjectType `json:"type,omitempty"`
	ID           uuid.UUID           `json:"id,omitempty"`
	// PlanID is the unique identifier for the plan. This is a duplicate of ID. All other items have ID and PlanID.
	// While a plan technically doesn't need both, this fits well into the model. While it can be worked around,
	// it causes all kinds of subtle bugs. By having both it makes everything easier.
	PlanID          uuid.UUID              `json:"planID,omitempty"`
	GroupID         uuid.UUID              `json:"groupID,omitempty"`
	Name            string                 `json:"name,omitempty"`
	Descr           string                 `json:"descr,omitempty"`
	Meta            []byte                 `json:"meta,omitempty"`
	BypassChecks    uuid.UUID              `json:"bypassChecks,omitempty"`
	PreChecks       uuid.UUID              `json:"preChecks,omitempty"`
	PostChecks      uuid.UUID              `json:"postChecks,omitempty"`
	ContChecks      uuid.UUID              `json:"contChecks,omitempty"`
	DeferredChecks  uuid.UUID              `json:"deferredChecks,omitempty"`
	DeferredActions uuid.UUID              `json:"deferredActions,omitempty"`
	Blocks          []uuid.UUID            `json:"blocks,omitempty"`
	StateStatus     workflow.Status        `json:"stateStatus,omitempty"`
	StateStart      time.Time              `json:"stateStart,omitempty"`
	StateEnd        time.Time              `json:"stateEnd,omitempty"`
	SubmitTime      time.Time              `json:"submitTime,omitempty"`
	Reason          workflow.FailureReason `json:"reason,omitempty"`
	// RuntimeUpdate is Plan.RuntimeUpdate, the heartbeat startup recovery ages a running Plan out by. Plan documents
	// written before it existed do not have it.
	RuntimeUpdate time.Time `json:"runtimeUpdate,omitempty"`

	ETag azcore.ETag `json:"_etag,omitempty"`
}

type blocksEntry struct {
	PartitionKey      string               `json:"partitionKey"`
	Swarm             string               `json:"swarm"`
	Type              workflow.ObjectType  `json:"type,omitempty"`
	ID                uuid.UUID            `json:"id,omitempty"`
	Key               uuid.UUID            `json:"key,omitempty"`
	PlanID            uuid.UUID            `json:"planID,omitempty"`
	Name              string               `json:"name,omitempty"`
	Descr             string               `json:"descr,omitempty"`
	Pos               int                  `json:"pos,omitempty"`
	EntranceDelay     isoduration.Duration `json:"entranceDelay,omitempty"`
	ExitDelay         isoduration.Duration `json:"exitDelay,omitempty"`
	BypassIfBypassed  []uuid.UUID          `json:"bypassIfBypassed,omitempty"`
	BypassChecks      uuid.UUID            `json:"bypassChecks,omitempty"`
	PreChecks         uuid.UUID            `json:"preChecks,omitempty"`
	PostChecks        uuid.UUID            `json:"postChecks,omitempty"`
	ContChecks        uuid.UUID            `json:"contChecks,omitempty"`
	DeferredChecks    uuid.UUID            `json:"deferredChecks,omitempty"`
	Sequences         []uuid.UUID          `json:"sequences,omitempty"`
	Concurrency       int                  `json:"concurrency,omitempty"`
	ToleratedFailures int                  `json:"toleratedFailures,omitempty"`
	StateStatus       workflow.Status      `json:"stateStatus,omitempty"`
	StateStart        time.Time            `json:"stateStart,omitempty"`
	StateEnd          time.Time            `json:"stateEnd,omitempty"`

	ETag azcore.ETag `json:"_etag,omitempty"`
}

type checksEntry struct {
	PartitionKey string               `json:"partitionKey"`
	Swarm        string               `json:"swarm"`
	Type         workflow.ObjectType  `json:"type,omitempty"`
	ID           uuid.UUID            `json:"id,omitempty"`
	Key          uuid.UUID            `json:"key,omitempty"`
	PlanID       uuid.UUID            `json:"planID,omitempty"`
	Actions      []uuid.UUID          `json:"actions,omitempty"`
	Delay        isoduration.Duration `json:"delay,omitempty"`
	StateStatus  workflow.Status      `json:"stateStatus,omitempty"`
	StateStart   time.Time            `json:"stateStart,omitempty"`
	StateEnd     time.Time            `json:"stateEnd,omitempty"`

	ETag azcore.ETag `json:"_etag,omitempty"`
}

type sequencesEntry struct {
	PartitionKey string              `json:"partitionKey"`
	Swarm        string              `json:"swarm"`
	Type         workflow.ObjectType `json:"type,omitempty"`
	ID           uuid.UUID           `json:"id,omitempty"`
	Key          uuid.UUID           `json:"key,omitempty"`
	PlanID       uuid.UUID           `json:"planID,omitempty"`
	Name         string              `json:"name,omitempty"`
	Descr        string              `json:"descr,omitempty"`
	Pos          int                 `json:"pos,omitempty"`
	Actions      []uuid.UUID         `json:"actions,omitempty"`
	StateStatus  workflow.Status     `json:"stateStatus,omitempty"`
	StateStart   time.Time           `json:"stateStart,omitempty"`
	StateEnd     time.Time           `json:"stateEnd,omitempty"`

	ETag azcore.ETag `json:"_etag,omitempty"`
}

type deferredActionsEntry struct {
	PartitionKey    string              `json:"partitionKey"`
	Swarm           string              `json:"swarm"`
	Type            workflow.ObjectType `json:"type,omitempty"`
	ID              uuid.UUID           `json:"id,omitempty"`
	PlanID          uuid.UUID           `json:"planID,omitempty"`
	DeferredBatches []uuid.UUID         `json:"deferredBatches,omitempty"`
	StateStatus     workflow.Status     `json:"stateStatus,omitempty"`
	StateStart      time.Time           `json:"stateStart,omitempty"`
	StateEnd        time.Time           `json:"stateEnd,omitempty"`

	ETag azcore.ETag `json:"_etag,omitempty"`
}

type deferBatchesEntry struct {
	PartitionKey      string                `json:"partitionKey"`
	Swarm             string                `json:"swarm"`
	Type              workflow.ObjectType   `json:"type,omitempty"`
	ID                uuid.UUID             `json:"id,omitempty"`
	Key               uuid.UUID             `json:"key,omitempty"`
	PlanID            uuid.UUID             `json:"planID,omitempty"`
	DeferredActionsID uuid.UUID             `json:"deferredActionsID,omitempty"`
	When              workflow.WhenDeferred `json:"when,omitempty"`
	Pos               int                   `json:"pos,omitempty"`
	FailElement       bool                  `json:"failElement,omitempty"`
	Name              string                `json:"name,omitempty"`
	Descr             string                `json:"descr,omitempty"`
	Actions           []uuid.UUID           `json:"actions,omitempty"`
	StateStatus       workflow.Status       `json:"stateStatus,omitempty"`
	StateStart        time.Time             `json:"stateStart,omitempty"`
	StateEnd          time.Time             `json:"stateEnd,omitempty"`

	ETag azcore.ETag `json:"_etag,omitempty"`
}

type actionsEntry struct {
	PartitionKey string               `json:"partitionKey"`
	Swarm        string               `json:"swarm"`
	Type         workflow.ObjectType  `json:"type,omitempty"`
	ID           uuid.UUID            `json:"id,omitempty"`
	Key          uuid.UUID            `json:"key,omitempty"`
	PlanID       uuid.UUID            `json:"planID,omitempty"`
	Name         string               `json:"name,omitempty"`
	Descr        string               `json:"descr,omitempty"`
	Pos          int                  `json:"pos,omitempty"`
	Plugin       string               `json:"plugin,omitempty"`
	Timeout      isoduration.Duration `json:"timeout,omitempty"`
	Retries      int                  `json:"retries,omitempty"`
	Req          []byte               `json:"req,omitempty"`
	Attempts     []byte               `json:"attempts,omitempty"`
	StateStatus  workflow.Status      `json:"stateStatus,omitempty"`
	StateStart   time.Time            `json:"stateStart,omitempty"`
	StateEnd     time.Time            `json:"stateEnd,omitempty"`

	ETag azcore.ETag `json:"_etag,omitempty"`
}

// ok, to deal with the fact that we can't do multiple partition keys in the go sdk, we are going to put all an index
// for searching into a single partition key. This will be the partition key will contain only the search index.
// Without any compression, about 500K entries make about 109MiB. So this should hold us for a while, especially if we are
// going to do 30/60/90 day retention.
type searchEntry struct {
	PartitionKey string          `json:"partitionKey"`
	Swarm        string          `json:"swarm"`
	Name         string          `json:"name,omitempty"`
	Descr        string          `json:"descr,omitempty"`
	ID           uuid.UUID       `json:"id,omitempty"`
	GroupID      uuid.UUID       `json:"groupID,omitempty"`
	SubmitTime   time.Time       `json:"submitTime,omitempty"`
	StateStatus  workflow.Status `json:"stateStatus,omitempty"`
	StateStart   time.Time       `json:"stateStart,omitempty"`
	StateEnd     time.Time       `json:"stateEnd,omitempty"`
}

// equal reports whether s and o hold the same values. Times are compared with Equal, as a time read back from a
// document can have a different location than the one written.
func (s searchEntry) equal(o searchEntry) bool {
	return s.PartitionKey == o.PartitionKey && s.Swarm == o.Swarm && s.Name == o.Name && s.Descr == o.Descr &&
		s.ID == o.ID && s.GroupID == o.GroupID && s.SubmitTime.Equal(o.SubmitTime) && s.StateStatus == o.StateStatus &&
		s.StateStart.Equal(o.StateStart) && s.StateEnd.Equal(o.StateEnd)
}
