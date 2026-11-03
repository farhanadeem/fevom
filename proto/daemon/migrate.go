package daemon

import "context"

const (
	MethodMigrateSources     = "migrate.sources"
	MethodMigrateStartSource = "migrate.start_source"
	MethodMigrateStopSource  = "migrate.stop_source"
	MethodDockerMigrate      = "docker.migrate"
)

const (
	SourceRunning  = "running"
	SourceStopped  = "stopped"
	SourceMissing  = "missing"
	SourceUnusable = "unusable"
)

const (
	SourceDockerDesktop = "docker-desktop"
	SourceColima        = "colima"
	SourceRancher       = "rancher-desktop"
	SourcePodman        = "podman"
	SourceOther         = "other"
)

const (
	MigratePhaseSource     = "source"
	MigratePhasePlan       = "plan"
	MigratePhaseNetworks   = "networks"
	MigratePhaseImages     = "images"
	MigratePhaseVolumes    = "volumes"
	MigratePhaseContainers = "containers"
	MigratePhaseStart      = "start"
)

const (
	MigrateCopy    = "copied"
	MigratePresent = "present"
	MigrateSkipped = "skipped"
	MigrateFailed  = "failed"
)

type MigrateSource struct {
	ID              string   `json:"id,omitempty"`
	Socket          string   `json:"socket"`
	Found           []string `json:"found"`
	State           string   `json:"state"`
	Kind            string   `json:"kind"`
	CanStart        bool     `json:"can_start,omitempty"`
	Name            string   `json:"name,omitempty"`
	OperatingSystem string   `json:"operating_system,omitempty"`
	Version         string   `json:"version,omitempty"`
	Architecture    string   `json:"architecture,omitempty"`
	Containers      int      `json:"containers"`
	Images          int      `json:"images"`
	Volumes         int      `json:"volumes"`
	Networks        int      `json:"networks"`
	Error           string   `json:"error,omitempty"`
}

type MigrateSources struct {
	Sources []MigrateSource `json:"sources"`
}

type MigrateSourceParams struct {
	Source string `json:"source"`
}

type MigrateParams struct {
	Source  string   `json:"source"`
	Kinds   []string `json:"kinds,omitempty"`
	Only    []string `json:"only,omitempty"`
	All     bool     `json:"all,omitempty"`
	Force   bool     `json:"force,omitempty"`
	Start   bool     `json:"start,omitempty"`
	NoPause bool     `json:"no_pause,omitempty"`
	DryRun  bool     `json:"dry_run,omitempty"`
}

type MigrateItem struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	MS     int64  `json:"ms,omitempty"`
}

type MigrateResult struct {
	Source        MigrateSource `json:"source"`
	Items         []MigrateItem `json:"items"`
	Copied        int           `json:"copied"`
	Present       int           `json:"present"`
	Skipped       int           `json:"skipped"`
	Failed        int           `json:"failed"`
	Running       []string      `json:"running,omitempty"`
	Started       []string      `json:"started,omitempty"`
	NotStarted    []MigrateItem `json:"not_started,omitempty"`
	Warnings      []string      `json:"warnings,omitempty"`
	SourceStarted bool          `json:"source_started,omitempty"`
	DryRun        bool          `json:"dry_run,omitempty"`
}

func (c *Client) MigrateSources(ctx context.Context) ([]MigrateSource, error) {
	var r MigrateSources
	return r.Sources, c.conn.Call(ctx, MethodMigrateSources, Empty{}, &r)
}

func (c *Client) StartMigrateSource(ctx context.Context, source string) (*Operation, error) {
	var r Operation
	return &r, c.conn.Call(ctx, MethodMigrateStartSource, MigrateSourceParams{Source: source}, &r)
}

func (c *Client) StopMigrateSource(ctx context.Context, source string) (*Operation, error) {
	var r Operation
	return &r, c.conn.Call(ctx, MethodMigrateStopSource, MigrateSourceParams{Source: source}, &r)
}

func (c *Client) DockerMigrate(ctx context.Context, p MigrateParams) (*Operation, error) {
	var r Operation
	return &r, c.conn.Call(ctx, MethodDockerMigrate, p, &r)
}
