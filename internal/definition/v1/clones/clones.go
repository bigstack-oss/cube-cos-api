package clones

import "time"

const (
	Module = "clones"

	Db             = "clones"
	TaskCollection = "tasks"
)

type State string

const (
	Processing State = "processing"
	Succeeded  State = "succeeded"
	Failed     State = "failed"
)

type Step string

const (
	Accepted            Step = "accepted"
	Snapshotting        Step = "snapshotting"
	CreatingVolumes     Step = "creatingVolumes"
	CreatingPorts       Step = "creatingPorts"
	Booting             Step = "booting"
	RemovingAddresses   Step = "removingAddresses"
	RemovingTemporaries Step = "removingTemporaries"
	RollingBack         Step = "rollingBack"
	Done                Step = "done"
)

type Request struct {
	Name     string   `json:"name"`
	Networks []string `json:"networks"`
}

// Resources are the OpenStack resources a clone task created. Each id is
// recorded as soon as OpenStack returns it, so a failed task removes exactly
// what it created and nothing else.
type Resources struct {
	Images    []string `json:"images" bson:"images"`
	Snapshots []string `json:"snapshots" bson:"snapshots"`
	Volumes   []string `json:"volumes" bson:"volumes"`
	Ports     []string `json:"ports" bson:"ports"`
	Server    string   `json:"server" bson:"server"`
}

// Task is one clone, from the request to the clone being active or the
// failure being cleaned up.
type Task struct {
	Id             string    `json:"id" bson:"id"`
	SourceServerId string    `json:"sourceServerId" bson:"sourceServerId"`
	Name           string    `json:"name" bson:"name"`
	Networks       []string  `json:"-" bson:"networks"`
	ProjectId      string    `json:"-" bson:"projectId"`
	User           string    `json:"-" bson:"user"`
	State          State     `json:"state" bson:"state"`
	Step           Step      `json:"step" bson:"step"`
	ServerId       string    `json:"serverId,omitempty" bson:"serverId"`
	Error          string    `json:"error,omitempty" bson:"error"`
	CleanupError   string    `json:"cleanupError,omitempty" bson:"cleanupError"`
	Created        Resources `json:"-" bson:"created"`
	CreatedAt      time.Time `json:"createdAt" bson:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt" bson:"updatedAt"`
}
