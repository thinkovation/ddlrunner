package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Clones are long-lived local Postgres containers holding a copy of a
// configured database, for development and testing.
//
// Lifecycle of a clone of source "production":
//
//	ddlrunner-clone-production-building   created, dumped into, restored
//	ddlrunner-clone-production            renamed on success (replacing any old clone)
//
// A "-building" container with no job running was interrupted and is shown as such.
// Only containers labelled ddlrunner.clone are ever removed.
const (
	cloneLabel     = "ddlrunner.clone" // value: source database name
	cloneModeLabel = "ddlrunner.clone.mode"
	cloneDBLabel   = "ddlrunner.clone.db"
	clonePrefix    = "ddlrunner-clone-"
	buildingSuffix = "-building" // new clone while it's being built
	oldSuffix      = "-old"      // previous clone while a replacement is swapped in
)

// Clone statuses.
const (
	CloneCreating    = "creating"
	CloneReady       = "ready"
	CloneStopped     = "stopped"
	CloneInterrupted = "interrupted"
	CloneFailed      = "failed"
)

// CloneRequest is the body of POST /api/clones.
type CloneRequest struct {
	Source  string `json:"source"`
	Mode    string `json:"mode"`    // "schema" or "full"
	Image   string `json:"image"`   // optional; default matches the source's major version
	Replace bool   `json:"replace"` // replace an existing clone of the same source
	// Confirmation must equal Source when the source database is protected.
	Confirmation string `json:"confirmation"`
}

// CloneInfo describes one clone (or clone job) for the API.
type CloneInfo struct {
	Name     string   `json:"name"` // container name; use it to remove the clone
	Source   string   `json:"source"`
	Mode     string   `json:"mode"`
	Image    string   `json:"image,omitempty"`
	Status   string   `json:"status"`
	Step     string   `json:"step,omitempty"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	Database string   `json:"database,omitempty"`
	Host     string   `json:"host,omitempty"`     // set when ready
	Port     string   `json:"port,omitempty"`     // set when ready
	User     string   `json:"user,omitempty"`     // set when ready
	Password string   `json:"password,omitempty"` // set when ready (random, local-only)
	DSN      string   `json:"dsn,omitempty"`
	Created  string   `json:"created,omitempty"`
}

// Cloner creates, lists and removes clone containers.
type Cloner struct {
	docker  dockerCLI
	err     error // why cloning is unavailable
	tools   *PgTools
	lookup  func(name string) (DatabaseConfig, *sql.DB, bool)
	timeout time.Duration
	images  []string // extra allowed images (path.Match patterns) from clone_images
	history *History

	mu     sync.Mutex
	jobs   map[string]*CloneInfo // keyed by final container name
	builds sync.WaitGroup        // running build goroutines, waited for at shutdown
}

func NewCloner(cfg *Config, tools *PgTools, h *History, lookup func(string) (DatabaseConfig, *sql.DB, bool)) *Cloner {
	c := &Cloner{tools: tools, lookup: lookup, timeout: cfg.backupTimeout, images: cfg.CloneImages, history: h, jobs: map[string]*CloneInfo{}}
	path, err := findDocker(cfg.DockerPath)
	if err != nil {
		c.err = err
		return c
	}
	c.docker = dockerCLI(path)
	if err := tools.RestoreAvailable(); err != nil {
		c.err = fmt.Errorf("cloning needs pg_dump and pg_restore: %w", err)
	}
	return c
}

// Wait blocks until all running clone builds have finished.
func (c *Cloner) Wait() { c.builds.Wait() }

// Busy reports whether any clone is being built.
func (c *Cloner) Busy() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, j := range c.jobs {
		if j.Status == CloneCreating {
			return true
		}
	}
	return false
}

// Available returns nil if docker, pg_dump and pg_restore were found.
func (c *Cloner) Available() error { return c.err }

func cloneName(source string) string { return clonePrefix + strings.ToLower(safeFileName(source)) }

// validCloneName matches names DDL Runner itself generates (see cloneName).
var validCloneName = regexp.MustCompile(`^ddlrunner-clone-[a-z0-9._-]+$`)

// Image references: official postgres images are always allowed; anything
// else must match a clone_images pattern. The image runs with the clone's
// data, so an arbitrary image would be a data-exfiltration path.
var (
	imageRef         = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*(:[A-Za-z0-9._-]+)?(@sha256:[a-f0-9]{64})?$`)
	officialPostgres = regexp.MustCompile(`^(docker\.io/)?(library/)?postgres:[0-9]+(\.[0-9]+)?(-alpine|-bookworm|-bullseye|-trixie)?$`)
)

func (c *Cloner) imageAllowed(image string) error {
	if !imageRef.MatchString(image) {
		return fmt.Errorf("%q is not a valid image reference", image)
	}
	if officialPostgres.MatchString(image) {
		return nil
	}
	for _, p := range c.images {
		if ok, _ := path.Match(p, image); ok {
			return nil
		}
	}
	return fmt.Errorf("image %q is not allowed: official postgres:<version>[-alpine] images are always allowed; "+
		"add others to clone_images in the config", image)
}

// imageForVersion maps server_version_num (e.g. 160004) to a matching image.
func imageForVersion(num int) string {
	if num >= 100000 {
		return fmt.Sprintf("postgres:%d-alpine", num/10000)
	}
	return fmt.Sprintf("postgres:%d.%d-alpine", num/10000, (num/100)%100)
}

func cloneDSN(password, port, db string) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword("postgres", password),
		Host:     "127.0.0.1:" + port,
		Path:     "/" + db,
		RawQuery: "sslmode=disable",
	}
	return u.String()
}

// --- container inspection ---------------------------------------------------

type containerInfo struct {
	ID       string
	Name     string
	Created  string
	Running  bool
	Image    string
	Labels   map[string]string
	Password string
	Port     string
}

func (c *Cloner) inspect(ctx context.Context, ids []string) ([]containerInfo, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out, err := c.docker.cmd(ctx, append([]string{"inspect"}, ids...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("docker inspect: %s", firstLine(out, err))
	}
	var raw []struct {
		ID      string `json:"Id"`
		Name    string
		Created string
		State   struct{ Running bool }
		Config  struct {
			Image  string
			Labels map[string]string
			Env    []string
		}
		NetworkSettings struct {
			Ports map[string][]struct{ HostIp, HostPort string }
		}
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("docker inspect: %w", err)
	}
	infos := make([]containerInfo, 0, len(raw))
	for _, r := range raw {
		ci := containerInfo{
			ID: r.ID, Name: strings.TrimPrefix(r.Name, "/"), Created: r.Created,
			Running: r.State.Running, Image: r.Config.Image, Labels: r.Config.Labels,
		}
		for _, e := range r.Config.Env {
			if v, ok := strings.CutPrefix(e, "POSTGRES_PASSWORD="); ok {
				ci.Password = v
			}
		}
		if p := r.NetworkSettings.Ports["5432/tcp"]; len(p) > 0 {
			ci.Port = p[0].HostPort
		}
		infos = append(infos, ci)
	}
	return infos, nil
}

func (c *Cloner) psIDs(ctx context.Context, filter string) ([]string, error) {
	out, err := c.docker.cmd(ctx, "ps", "-a", "--filter", filter, "--format", "{{.ID}}").Output()
	if err != nil {
		return nil, fmt.Errorf("docker ps: %s", firstLine(out, err))
	}
	return strings.Fields(string(out)), nil
}

// find returns the container with exactly this name, or nil.
func (c *Cloner) find(ctx context.Context, name string) (*containerInfo, error) {
	ids, err := c.psIDs(ctx, "name=^/"+regexp.QuoteMeta(name)+"$")
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	infos, err := c.inspect(ctx, ids[:1])
	if err != nil || len(infos) == 0 {
		return nil, err
	}
	return &infos[0], nil
}

func (c *Cloner) removeContainer(ctx context.Context, ci *containerInfo) error {
	if ci.Labels[cloneLabel] == "" {
		return errorf(ErrConflict, "container %q was not created by ddlrunner; refusing to remove it", ci.Name)
	}
	// -v also removes the anonymous data volume, which can be large for full clones.
	if out, err := c.docker.cmd(ctx, "rm", "-f", "-v", ci.ID).CombinedOutput(); err != nil {
		return fmt.Errorf("docker rm: %s", firstLine(out, err))
	}
	return nil
}

// --- API operations ---------------------------------------------------------

// List returns all clones and in-progress or failed clone jobs.
func (c *Cloner) List(ctx context.Context) ([]CloneInfo, error) {
	if c.err != nil {
		return []CloneInfo{}, nil
	}
	ids, err := c.psIDs(ctx, "label="+cloneLabel)
	if err != nil {
		return nil, err
	}
	containers, err := c.inspect(ctx, ids)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	out := []CloneInfo{}
	for _, ci := range containers {
		final := strings.TrimSuffix(strings.TrimSuffix(ci.Name, buildingSuffix), oldSuffix)
		building := strings.HasSuffix(ci.Name, buildingSuffix)
		aside := strings.HasSuffix(ci.Name, oldSuffix)
		job := c.jobs[final]
		creating := job != nil && job.Status == CloneCreating
		if (building || aside) && job != nil && job.Status != CloneFailed {
			// Being built or swapped right now (or just finished: docker ps ran
			// before we took the lock). The job entry describes it.
			continue
		}
		info := CloneInfo{
			Name: ci.Name, Source: ci.Labels[cloneLabel], Mode: ci.Labels[cloneModeLabel],
			Database: ci.Labels[cloneDBLabel], Image: ci.Image, Created: ci.Created,
		}
		switch {
		case building:
			info.Status = CloneInterrupted
			info.Error = "the clone was interrupted before it finished; remove it and clone again"
		case aside:
			info.Status = CloneInterrupted
			info.Error = "previous clone left over from an interrupted replacement; remove it"
		case ci.Running && ci.Port != "":
			info.Status = CloneReady
			info.Host, info.Port, info.User, info.Password = "127.0.0.1", ci.Port, "postgres", ci.Password
			info.DSN = cloneDSN(ci.Password, ci.Port, info.Database)
		default:
			info.Status = CloneStopped
		}
		if !building && creating {
			info.Step = "a replacement is being built; this clone stays usable until it's ready"
		}
		if !building && job != nil && job.Status == CloneReady {
			info.Warnings = job.Warnings
		}
		out = append(out, info)
	}
	for _, job := range c.jobs {
		if job.Status == CloneCreating || job.Status == CloneFailed {
			out = append(out, *job)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Source != out[j].Source {
			return out[i].Source < out[j].Source
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Start validates the request and builds the clone in the background.
func (c *Cloner) Start(req CloneRequest, remoteAddr string) (CloneInfo, error) {
	if c.err != nil {
		return CloneInfo{}, errorf(ErrUnavailable, "cloning is unavailable: %v", c.err)
	}
	dc, db, ok := c.lookup(req.Source)
	if !ok {
		return CloneInfo{}, errorf(ErrInvalid, "unknown database: %s", req.Source)
	}
	if dc.Dialect() != DialectPostgres {
		return CloneInfo{}, errorf(ErrInvalid, "cloning is only supported for postgres databases")
	}
	if req.Mode != BackupSchema && req.Mode != BackupFull {
		return CloneInfo{}, errorf(ErrInvalid, `mode must be "schema" or "full"`)
	}
	if req.Image != "" {
		if err := c.imageAllowed(req.Image); err != nil {
			return CloneInfo{}, errorf(ErrInvalid, "%v", err)
		}
	}
	if dc.Protected && req.Confirmation != dc.Name {
		return CloneInfo{}, errorf(ErrInvalid, "database %s is protected: confirmation required to clone it", dc.Name)
	}

	final := cloneName(dc.Name)
	building := final + buildingSuffix
	job := &CloneInfo{Name: building, Source: dc.Name, Mode: req.Mode, Image: req.Image, Status: CloneCreating, Step: "checking existing containers"}

	c.mu.Lock()
	if j := c.jobs[final]; j != nil && j.Status == CloneCreating {
		c.mu.Unlock()
		return CloneInfo{}, errorf(ErrConflict, "a clone of %s is already being created", dc.Name)
	}
	c.jobs[final] = job // reserve the slot
	c.mu.Unlock()
	fail := func(err error) (CloneInfo, error) {
		c.mu.Lock()
		delete(c.jobs, final)
		c.mu.Unlock()
		return CloneInfo{}, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	existing, err := c.find(ctx, final)
	if err != nil {
		return fail(err)
	}
	if existing != nil {
		if existing.Labels[cloneLabel] == "" {
			return fail(errorf(ErrConflict, "a container named %q exists that was not created by ddlrunner; remove or rename it", final))
		}
		if !req.Replace {
			return fail(&userError{kind: ErrConflict, exists: true, msg: fmt.Sprintf("a clone of %s already exists (%s)", dc.Name, final)})
		}
	}
	if stale, err := c.find(ctx, building); err != nil {
		return fail(err)
	} else if stale != nil {
		if err := c.removeContainer(ctx, stale); err != nil {
			return fail(err)
		}
	}

	historyID := randomHex(8)
	c.record(HistoryEntry{ID: historyID, Kind: KindClone, Event: EventStarted, RemoteAddr: remoteAddr,
		Clone: &HistoryClone{Source: dc.Name, Mode: req.Mode, Image: req.Image, Container: final, Status: CloneCreating}})

	c.builds.Add(1)
	go func() {
		defer c.builds.Done()
		c.build(job, dc, db, req, historyID, remoteAddr)
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	return *job, nil
}

// Remove deletes a clone container (or dismisses a failed job).
func (c *Cloner) Remove(ctx context.Context, name, remoteAddr string) error {
	if c.err != nil {
		return errorf(ErrUnavailable, "cloning is unavailable: %v", c.err)
	}
	if !validCloneName.MatchString(name) {
		return errorf(ErrInvalid, "%q is not a clone", name)
	}
	key := strings.TrimSuffix(name, buildingSuffix)
	c.mu.Lock()
	var job *CloneInfo
	if j := c.jobs[key]; j != nil {
		snap := *j // copy under the lock: build() updates jobs concurrently
		job = &snap
	}
	c.mu.Unlock()
	if job != nil && job.Status == CloneCreating && job.Name == name {
		return errorf(ErrConflict, "this clone is still being created")
	}

	ci, err := c.find(ctx, name)
	if err != nil {
		return err
	}
	if ci == nil {
		if job != nil && job.Status == CloneFailed {
			c.mu.Lock()
			delete(c.jobs, key)
			c.mu.Unlock()
			return nil
		}
		return errorf(ErrNotFound, "no clone named %q", name)
	}
	if err := c.removeContainer(ctx, ci); err != nil {
		return err
	}
	log.Printf("clone: removed container %s", name)
	c.record(HistoryEntry{ID: randomHex(8), Kind: KindCloneRemove, Event: EventFinished, RemoteAddr: remoteAddr,
		Clone: &HistoryClone{Source: ci.Labels[cloneLabel], Mode: ci.Labels[cloneModeLabel], Image: ci.Image, Container: name, Status: "removed"}})
	c.mu.Lock()
	if j := c.jobs[key]; j != nil && j.Status != CloneCreating {
		delete(c.jobs, key)
	}
	c.mu.Unlock()
	return nil
}

// --- building a clone --------------------------------------------------------

func (c *Cloner) build(job *CloneInfo, dc DatabaseConfig, db *sql.DB, req CloneRequest, historyID, remoteAddr string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*c.timeout+10*time.Minute)
	defer cancel()
	start := time.Now()
	warnings, err := c.doBuild(ctx, job, dc, db, req)

	c.mu.Lock()
	job.Step = ""
	job.Warnings = warnings
	if err != nil {
		job.Status = CloneFailed
		job.Error = err.Error()
		log.Printf("clone %s: FAILED after %s: %v", dc.Name, time.Since(start).Round(time.Second), err)
	} else {
		job.Status = CloneReady
		job.Name = cloneName(dc.Name)
		log.Printf("clone %s: ready as %s after %s (%d restore warning(s))", dc.Name, job.Name, time.Since(start).Round(time.Second), len(warnings))
	}
	final := *job
	c.mu.Unlock()

	c.record(HistoryEntry{ID: historyID, Kind: KindClone, Event: EventFinished, RemoteAddr: remoteAddr,
		Clone: &HistoryClone{Source: dc.Name, Mode: req.Mode, Image: final.Image, Container: cloneName(dc.Name),
			Status: final.Status, Error: final.Error}})
}

// record appends to the audit log; a failure is logged, not fatal.
func (c *Cloner) record(e HistoryEntry) {
	e.Time = time.Now().UTC()
	if err := c.history.Append(e); err != nil {
		log.Printf("WARNING: could not write history: %v", err)
	}
}

func (c *Cloner) doBuild(ctx context.Context, job *CloneInfo, dc DatabaseConfig, db *sql.DB, req CloneRequest) (warnings []string, err error) {
	step := func(format string, args ...any) {
		s := fmt.Sprintf(format, args...)
		c.mu.Lock()
		job.Step = s
		c.mu.Unlock()
		log.Printf("clone %s: %s", dc.Name, s)
	}
	final := cloneName(dc.Name)
	building := final + buildingSuffix

	// 1. Match the source's major version, and find its database name.
	image := req.Image
	if image == "" {
		step("checking source server version")
		var num int
		if err := db.QueryRowContext(ctx, "SELECT current_setting('server_version_num')::int").Scan(&num); err != nil {
			return nil, fmt.Errorf("connecting to %s: %w", dc.Name, err)
		}
		image = imageForVersion(num)
	}
	pcfg, err := pgconn.ParseConfig(dc.DSN)
	if err != nil {
		return nil, fmt.Errorf("parsing dsn: %w", err)
	}
	dbName := pcfg.Database
	if dbName == "" {
		dbName = "postgres"
	}
	c.mu.Lock()
	job.Image, job.Database = image, dbName
	c.mu.Unlock()

	// 2. Dump the source with the local pg_dump.
	tmp, err := os.CreateTemp("", "ddlrunner-clone-*.dump")
	if err != nil {
		return nil, err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	what := "schema only"
	if req.Mode == BackupFull {
		what = "schema + data"
	}
	step("dumping %s (%s)", dc.Name, what)
	dumpArgs := []string{"--format=custom"}
	if req.Mode == BackupSchema {
		dumpArgs = append(dumpArgs, "--schema-only")
	}
	if err := c.tools.DumpFile(ctx, dc.DSN, tmp.Name(), c.timeout, dumpArgs...); err != nil {
		return nil, err
	}
	var size int64
	if fi, err := os.Stat(tmp.Name()); err == nil {
		size = fi.Size()
	}

	// 3. Start the container (random port and password, localhost only).
	step("starting container from %s (dump is %s; the first run may download the image)", image, humanBytes(size))
	password := randomHex(16)
	run := c.docker.cmd(ctx, "run", "-d",
		"--name", building,
		"--label", cloneLabel+"="+dc.Name,
		"--label", cloneModeLabel+"="+req.Mode,
		"--label", cloneDBLabel+"="+dbName,
		"--restart", "unless-stopped",
		"-e", "POSTGRES_PASSWORD", // value comes from docker's environment, not the command line
		"-p", "127.0.0.1::5432",
		image)
	run.Env = childEnv("POSTGRES_PASSWORD=" + password)
	if out, err := run.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("docker run: %s", lastLine(out, err))
	}
	defer func() {
		if err != nil { // clean up the half-built container
			rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if ci, _ := c.find(rctx, building); ci != nil {
				c.removeContainer(rctx, ci)
			}
		}
	}()
	out, err := c.docker.cmd(ctx, "port", building, "5432/tcp").Output()
	if err != nil {
		return nil, fmt.Errorf("docker port: %s", firstLine(out, err))
	}
	port := parseDockerPort(string(out))

	step("waiting for Postgres to start")
	if err := c.docker.waitPostgres(ctx, building, cloneDSN(password, port, "postgres")); err != nil {
		return nil, err
	}
	if dbName != "postgres" {
		step("creating database %s", dbName)
		admin, err := sql.Open("pgx", cloneDSN(password, port, "postgres"))
		if err != nil {
			return nil, err
		}
		_, err = admin.ExecContext(ctx, "CREATE DATABASE "+pgx.Identifier{dbName}.Sanitize())
		admin.Close()
		if err != nil {
			return nil, fmt.Errorf("creating database: %w", err)
		}
	}

	// 4. Restore with the local pg_restore (same version as pg_dump).
	step("restoring %s into the container", humanBytes(size))
	warnings, err = c.restore(ctx, cloneDSN(password, port, dbName), tmp.Name(), req.Mode == BackupFull)
	if err != nil {
		return warnings, err
	}

	// 5. Swap in the new clone. Move any old clone aside first and delete it
	// only once the new one has its final name, so a failure never loses both.
	step("finishing")
	return warnings, c.swapIn(ctx, building, final)
}

// swapIn renames building → final, replacing (and finally removing) any
// existing clone at final. On failure the old clone is put back.
func (c *Cloner) swapIn(ctx context.Context, building, final string) error {
	aside := final + oldSuffix
	if stale, err := c.find(ctx, aside); err != nil {
		return err
	} else if stale != nil { // left by an earlier interrupted swap
		if err := c.removeContainer(ctx, stale); err != nil {
			return err
		}
	}
	old, err := c.find(ctx, final)
	if err != nil {
		return err
	}
	rename := func(from, to string) error {
		if out, err := c.docker.cmd(ctx, "rename", from, to).CombinedOutput(); err != nil {
			return fmt.Errorf("docker rename %s → %s: %s", from, to, firstLine(out, err))
		}
		return nil
	}
	if old != nil {
		if old.Labels[cloneLabel] == "" {
			return errorf(ErrConflict, "container %q was not created by ddlrunner; refusing to replace it", final)
		}
		if err := rename(final, aside); err != nil {
			return err
		}
	}
	if err := rename(building, final); err != nil {
		if old != nil {
			if rerr := rename(aside, final); rerr != nil {
				return fmt.Errorf("%v; additionally, restoring the previous clone failed: %v (it is still available as %s)", err, rerr, aside)
			}
		}
		return err
	}
	if old != nil {
		old.Name = aside
		if err := c.removeContainer(ctx, old); err != nil {
			log.Printf("clone: new clone is in place, but removing the previous one (%s) failed: %v", aside, err)
		}
	}
	return nil
}

// restore loads a custom-format dump. Errors that pg_restore skips over
// (e.g. extensions missing from the image) become warnings.
func (c *Cloner) restore(ctx context.Context, dsn, file string, parallel bool) ([]string, error) {
	args := []string{"--no-owner", "--no-privileges"}
	if parallel {
		args = append(args, "--jobs=4")
	}
	stderr, err := c.tools.RestoreFile(ctx, dsn, file, c.timeout, args...)
	var warnings []string
	for _, l := range strings.Split(stderr, "\n") {
		if l = strings.TrimSpace(l); strings.Contains(l, "error:") || strings.Contains(l, "ERROR") {
			if len(warnings) < 20 {
				warnings = append(warnings, l)
			}
		}
	}
	if err != nil && !strings.Contains(stderr, "errors ignored on restore") {
		return warnings, fmt.Errorf("pg_restore failed: %s", pgToolError(stderr, err))
	}
	return warnings, nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
