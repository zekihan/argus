// Package alert evaluates sampled incidents and reconciles notification delivery.
package alert

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/zekihan/go-commons/metrics"

	"github.com/zekihan/argus/internal/config"
	"github.com/zekihan/argus/internal/result"
	"github.com/zekihan/argus/internal/store"
)

const (
	pending   = "pending"
	firing    = "firing"
	resolving = "resolving"
	closed    = "closed"

	collectionDimension = "collection"
	staleReason         = "stale"
	flappingReason      = "flapping"

	SelfTestCollection = "argus"
	SelfTestItem       = "selftest"
	evaluationInterval = 10 * time.Second
	selfTestCycle      = 45 * time.Minute
)

type Key struct {
	Collection string `json:"collection"`
	Item       string `json:"item,omitempty"`
}

func (k Key) String() string {
	if k.Item == "" {
		return k.Collection
	}
	return k.Collection + "/" + k.Item
}

type Collection struct {
	Route, Scope, Producer, Gate string
	DependsOn                    []string
	Items                        []string
	Unit                         string
	Policy                       config.Policy
	Interval, MaxAge             time.Duration
	BuiltIn                      bool
	ItemSettings                 map[string]ItemSettings
}

// ItemSettings overrides scheduling and alert policy for an independently sampled item.
type ItemSettings struct {
	Producer, Gate   string
	DependsOn        []string
	Policy           config.Policy
	Interval, MaxAge time.Duration
}

type Options struct {
	Config      config.Alerting
	Collections []Collection
	Store       *store.Store
	Logger      *slog.Logger
	Metrics     *metrics.Registry
	QueueNow    func(...string)
	Now         func() time.Time
}

type Engine struct {
	mu sync.Mutex

	cfg     config.Alerting
	db      *store.Store
	logger  *slog.Logger
	metrics *metrics.Registry
	queue   func(...string)
	now     func() time.Time
	started time.Time

	collections map[string]*collectionState
	gates       map[string]*gate
	incidents   map[int64]*Incident
	dirty       map[int64]bool
	meta        map[string]string
	modeWrites  map[string]string
	mutes       []config.Mute

	shadowSince    time.Time
	shadowNotices  []store.Notification
	selfTestClosed *Incident
	testFired      time.Time
	testResolved   time.Time
	delivery       *delivery
}

type collectionState struct {
	Collection

	mode             string
	items            map[string]*sampleState
	subjects         map[string]*subject
	last             time.Time
	hasSummary       bool
	collectionFailed bool
	summarySince     time.Time
}

type sampleState struct {
	last, staleAt time.Time
	healthy       bool
	dimensions    map[string]string
	failures      []StatusFailure
	latency       *time.Duration
	started       time.Time
}

type subject struct {
	key      Key
	current  *Incident
	selfTest bool
}

type Incident struct {
	Key `json:"key"`

	ID       int64         `json:"id"`
	Mode     string        `json:"mode"`
	State    string        `json:"state"`
	Reason   string        `json:"reason"`
	Started  time.Time     `json:"started"`
	Fired    time.Time     `json:"fired,omitzero"`
	Passed   time.Time     `json:"passed,omitzero"`
	Closed   time.Time     `json:"closed,omitzero"`
	Last     time.Time     `json:"last"`
	Level    level         `json:"level"`
	Reminder time.Duration `json:"reminder"`

	// The legacy "continuous" field includes unrelated dimensions. Leave it
	// to the document's unknown-field handling for older readers.
	CollectorRun failureRun        `json:"collectorRun,omitzero"`
	Windows      map[string]window `json:"windows,omitempty"`
	Failures     []Failure         `json:"failures,omitempty"`
	Items        []string          `json:"items,omitempty"`
	CappedBy     string            `json:"cappedBy,omitempty"`
	Suppression  Suppression       `json:"suppression"`
	Real         Delivery          `json:"real"`
	Shadow       Delivery          `json:"shadow"`

	sampleStart     time.Time
	fresh           bool
	unknown         map[string]any
	unknownFailures map[string]map[string]any
}

type Suppression struct {
	Gate             string    `json:"gate,omitempty"`
	Collection       string    `json:"collection,omitempty"`
	GateSince        time.Time `json:"gateSince,omitzero"`
	CollectionSince  time.Time `json:"collectionSince,omitzero"`
	MaintenanceSince time.Time `json:"maintenanceSince,omitzero"`
	MuteSince        time.Time `json:"muteSince,omitzero"`
}

type Delivery struct {
	Level level     `json:"level"`
	At    time.Time `json:"at,omitzero"`
	Items []string  `json:"items,omitempty"`
	Error bool      `json:"error,omitempty"`
	Done  bool      `json:"done,omitempty"`
}

type window struct {
	Mature        bool       `json:"mature,omitempty"`
	Cap           string     `json:"cap,omitempty"`
	Continuous    failureRun `json:"continuous,omitzero"`
	Eligible      time.Time  `json:"eligible,omitzero"`
	EligibleCount int        `json:"eligibleCount"`
}

type failureRun struct {
	Start      time.Time         `json:"start"`
	Count      int               `json:"count"`
	Recoveries map[string]uint64 `json:"recoveries,omitempty"`
}

type Failure struct {
	Dimension string   `json:"dimension"`
	Reason    string   `json:"reason"`
	Items     []string `json:"items,omitempty"`
}

type level uint8

const (
	none level = iota
	quiet
	page
)

func severity(notify string) level {
	switch notify {
	case config.NotifyPage:
		return page
	case config.NotifyQuiet:
		return quiet
	default:
		return none
	}
}

func New(ctx context.Context, options Options) (*Engine, error) {
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	e := &Engine{
		cfg: options.Config, db: options.Store, logger: options.Logger, metrics: options.Metrics,
		queue: options.QueueNow, now: options.Now, started: options.Now(),
		collections: make(map[string]*collectionState), gates: make(map[string]*gate),
		incidents: make(map[int64]*Incident), dirty: make(map[int64]bool),
		modeWrites: make(map[string]string),
	}
	for _, mute := range e.cfg.Mute {
		if mute.Until.After(e.started) {
			e.mutes = append(e.mutes, mute)
		} else {
			e.logger.InfoContext(ctx, "Expired alert mute ignored", slog.String("item", mute.Item))
		}
	}
	for _, spec := range options.Collections {
		e.register(spec)
	}
	e.register(Collection{
		Route: SelfTestCollection, Gate: "", Items: []string{SelfTestItem},
		BuiltIn: true, Unit: config.UnitItem, Interval: time.Minute, MaxAge: 3 * time.Minute,
		Policy: config.Policy{Failure: config.FailurePolicy{
			Notify: config.NotifyQuiet, After: 2 * time.Minute, MinFailures: 2,
		}, ResolveAfter: 2 * time.Minute},
	})
	e.resolveGatePaths()
	e.logUnmatchedPatterns(ctx)
	if err := e.restore(ctx); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *Engine) Modes() map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()

	modes := make(map[string]string, len(e.collections))
	for route, c := range e.collections {
		modes[route] = c.mode
	}
	return modes
}

func (e *Engine) SelfTestOK(now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.selfTestOK(now)
}

// Run evaluates timed staleness and reconciles notifications on one clock.
func (e *Engine) Run(ctx context.Context) {
	ticker := time.NewTicker(evaluationInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		e.Tick(ctx, e.now())
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (e *Engine) Tick(ctx context.Context, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.stale(ctx, now)
	for _, i := range e.incidents {
		e.updateSuppression(i, now)
	}
	e.evaluateSelfTest(now)
	e.shadow(ctx, now)
	if e.delivery != nil {
		e.stageDelivery(ctx, now)
	}
	e.persist(ctx)
	if e.delivery != nil {
		e.observeNotifier(now)
	}
}

// Flush writes the final state after all sample and delivery workers have stopped.
func (e *Engine) Flush(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.persist(context.WithoutCancel(ctx))
}

func (e *Engine) SchedulerFailed(ctx context.Context) {
	e.logger.ErrorContext(ctx, "Probe scheduler failed")
}

func (e *Engine) register(spec Collection) {
	mode := e.cfg.EffectiveMode(spec.Route, spec.Scope)
	if spec.Route == SelfTestCollection {
		mode = e.cfg.EffectiveMode("", "")
	}
	c := &collectionState{
		Collection: spec, mode: mode,
		items: make(map[string]*sampleState), subjects: make(map[string]*subject),
	}
	e.collections[spec.Route] = c
	for _, item := range spec.Items {
		c.items[item] = &sampleState{}
	}
	e.registerGate(Key{Collection: spec.Route}, spec.Gate, spec.DependsOn)
	for name, item := range spec.ItemSettings {
		e.registerGate(Key{Collection: spec.Route, Item: name}, item.Gate, item.DependsOn)
	}
}

func (e *Engine) registerGate(key Key, name string, deps []string) {
	if name == "" {
		return
	}
	g := e.gates[name]
	if g == nil {
		g = &gate{dependsOn: deps}
		e.gates[name] = g
	}
	g.members = append(g.members, key)
}

func (c *collectionState) forItem(name string) *collectionState {
	settings, ok := c.ItemSettings[name]
	if !ok {
		return c
	}
	item := *c
	item.Gate, item.DependsOn, item.Producer = settings.Gate, settings.DependsOn, settings.Producer
	item.Policy, item.Interval, item.MaxAge = settings.Policy, settings.Interval, settings.MaxAge
	return &item
}

func (e *Engine) subjectCollection(key Key) *collectionState {
	return e.collections[key.Collection].forItem(key.Item)
}

func (c *collectionState) subject(item string) *subject {
	if s := c.subjects[item]; s != nil {
		return s
	}
	s := &subject{
		key:      Key{Collection: c.Route, Item: item},
		selfTest: c.Route == SelfTestCollection && item == SelfTestItem,
	}
	c.subjects[item] = s
	return s
}

func (e *Engine) restore(ctx context.Context) error {
	if e.db == nil {
		return nil
	}
	meta, err := e.db.AlertMeta(ctx)
	if err != nil {
		return err
	}
	e.meta = meta
	e.restoreGates(meta)
	for _, c := range e.collections {
		previous := meta[store.AlertModePrefix+c.Route]
		if c.Route != SelfTestCollection && previous != c.mode &&
			(previous != "" || c.mode != config.ModeOff) {
			e.modeWrites[store.AlertModePrefix+c.Route] = c.mode
		}
	}
	rows, err := e.db.ActiveIncidents(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if err := e.restoreIncident(ctx, row); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) alertingEnabled() bool {
	if e.cfg.EffectiveMode("", "") != config.ModeOff {
		return true
	}
	for _, c := range e.collections {
		if c.mode != config.ModeOff {
			return true
		}
	}
	return false
}

func (e *Engine) restoreOutboxReferences(ctx context.Context) error {
	rows, err := e.db.OutboxIncidents(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if e.incidents[row.ID] != nil {
			continue
		}
		if err := e.restoreIncident(ctx, row); err != nil {
			e.logger.WarnContext(ctx, "Alert outbox incident unavailable")
		}
	}
	return nil
}

func (e *Engine) restoreIncident(ctx context.Context, row store.Incident) error {
	var incident Incident
	if incident.load(row.Document) != nil || incident.ID != row.ID ||
		incident.Collection != row.Collection || incident.Item != row.Item {
		return errors.New("store: invalid incident")
	}
	if incident.Collection == SelfTestCollection && incident.Item == SelfTestItem {
		return nil
	}
	e.incidents[incident.ID] = &incident
	if incident.deliveryTest() {
		incident.fresh = true
		return nil
	}
	c := e.collections[incident.Collection]
	if !c.hasIncidentItem(incident.Item) {
		incident.fresh = true
		e.close(ctx, nil, &incident, e.started, "removed")
		e.mark(&incident)
		return nil
	}
	incident.Mode = c.mode
	incident.fresh = incident.State == closed
	if incident.fresh {
		e.mark(&incident)
	} else {
		c.subject(incident.Item).current = &incident
		c = c.forItem(incident.Item)
		if incident.Reason == flappingReason && e.gates[c.Gate] != nil {
			e.gates[c.Gate].flap = &incident
		}
	}
	return nil
}

func (c *collectionState) hasIncidentItem(item string) bool {
	if c == nil || (c.Unit != config.UnitItem && item != "") {
		return false
	}
	return c.ItemSettings == nil || c.items[item] != nil
}

func (e *Engine) selfTestOK(now time.Time) bool {
	return now.Sub(e.started) <= selfTestCycle ||
		(!e.testFired.IsZero() && !e.testResolved.IsZero() &&
			now.Sub(e.testFired) <= selfTestCycle && now.Sub(e.testResolved) <= selfTestCycle)
}

func randomID() int64 {
	var data [8]byte
	rand.Read(data[:])
	return int64(binary.BigEndian.Uint64(data[:]) >> 1)
}

func (e *Engine) newIncident(s *subject, c *collectionState, at time.Time) *Incident {
	id := randomID()
	for id == 0 || e.incidents[id] != nil {
		id = randomID()
	}
	i := &Incident{
		ID: id, Key: s.key, Mode: c.mode, Started: at, Windows: make(map[string]window),
		fresh: true,
	}
	s.current = i
	if s.selfTest {
		i.Mode = config.ModeOn
	} else {
		e.incidents[id] = i
	}
	return i
}

func (e *Engine) transition(ctx context.Context, i *Incident, next, reason string, at time.Time) {
	if i.State == next {
		return
	}
	i.State, i.Reason = next, reason
	if next == firing && i.Fired.IsZero() {
		i.Fired = at
	}
	e.logger.InfoContext(ctx, "Alert incident transition",
		slog.Int64("incidentId", i.ID),
		slog.String("transition", next),
		slog.String("item", result.SafeName(i.String())),
		slog.String("reason", reason),
	)
	e.observeIncident(i)
	e.mark(i)
}

func (e *Engine) close(ctx context.Context, s *subject, i *Incident, at time.Time, reason string) {
	if i.State != closed {
		i.Closed = at
		e.transition(ctx, i, closed, reason, at)
	}
	if s != nil {
		if s.selfTest && !i.Fired.IsZero() {
			e.selfTestClosed = i
		}
		s.current = nil
	}
}

func (e *Engine) mark(i *Incident) {
	if e.incidents[i.ID] == i {
		e.dirty[i.ID] = true
	}
}

func (e *Engine) incidentRows() []store.Incident {
	rows := make([]store.Incident, 0, len(e.dirty))
	for _, id := range slices.Sorted(maps.Keys(e.dirty)) {
		i := e.incidents[id]
		document, err := i.document()
		if err != nil {
			panic("invalid internal incident document")
		}
		rows = append(rows, store.Incident{
			ID: id, Collection: i.Collection, Item: i.Item, ClosedAt: i.Closed,
			Active: e.active(i), Document: document,
		})
	}
	return rows
}

func (e *Engine) active(i *Incident) bool {
	// The persisted delivered level and Done flag are the resolution
	// intent. Closing during groupWait leaves that intent on the active row.
	return i.State != closed || (e.delivery != nil && e.delivery.references[i.ID] > 0) ||
		(!i.Real.Done && i.Real.Level != none) ||
		(!i.Shadow.Done && i.Shadow.Level != none && i.Mode == config.ModeShadow)
}

func (e *Engine) persist(ctx context.Context) {
	update := store.AlertWrite{
		Incidents: e.incidentRows(), Notifications: e.shadowNotices, Meta: e.modeWrites,
	}
	if d := e.delivery; d != nil {
		d.collectWrites(&update)
	}
	if e.db != nil && hasAlertWrites(update) {
		writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := e.db.WriteAlerts(writeCtx, update); err != nil {
			e.logger.ErrorContext(
				ctx,
				"Alert store write failed",
				slog.String("code", store.Unpersisted),
			)
			return
		}
	}
	for id := range e.dirty {
		if !e.active(e.incidents[id]) {
			delete(e.incidents, id)
		}
	}
	clear(e.dirty)
	clear(e.modeWrites)
	e.shadowNotices = nil
	if d := e.delivery; d != nil {
		d.clearWrites()
	}
}

func hasAlertWrites(update store.AlertWrite) bool {
	return len(update.Incidents)+len(update.Notifications)+len(update.Enqueue)+
		len(update.Remove)+len(update.Meta) > 0
}
