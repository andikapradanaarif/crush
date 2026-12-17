package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/crush/internal/db"
	"github.com/charmbracelet/crush/internal/event"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
	"github.com/zeebo/xxh3"
)

type PlanItemStatus string

const (
	PlanItemPending    PlanItemStatus = "pending"
	PlanItemInProgress PlanItemStatus = "in_progress"
	PlanItemCompleted  PlanItemStatus = "completed"
)

// HashID returns the XXH3 hash of a session ID (UUID) as a hex string.
func HashID(id string) string {
	h := xxh3.New()
	h.WriteString(id)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// MintPlanItemID derives a plan item's deterministic ID: keyed items
// hash their key (a kept key survives content rewording, so inbound
// DependsOn refs stay valid), keyless items hash their content — the
// same derivation the legacy shim applies on read, so in-flight
// sessions mint stable IDs.
func MintPlanItemID(key, content string) string {
	h := xxh3.New()
	if key != "" {
		h.WriteString("key:" + key)
	} else {
		h.WriteString("content:" + content)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// PlanItem is a typed plan entry: the model-authored content plus the
// structure the harness can check — dependencies, evidence bindings,
// and a stable identity the model never writes directly.
type PlanItem struct {
	// ID is harness-minted on write (deterministic per MintPlanItemID);
	// model-authored IDs are ignored.
	ID string `json:"id,omitempty"`
	// Key is the model-authored slug DependsOn references — the
	// authoring handle minted IDs alone can't provide (a first write
	// has no IDs yet). Optional; required on dep targets in practice.
	Key            string         `json:"key,omitempty"`
	Content        string         `json:"content"`
	Status         PlanItemStatus `json:"status"`
	ActiveForm     string         `json:"active_form"`
	DependsOn      []string       `json:"depends_on,omitempty"`      // Minted item IDs.
	EvidenceChecks []string       `json:"evidence_checks,omitempty"` // Gate-bearing check names.
	EvidencePaths  []string       `json:"evidence_paths,omitempty"`  // Files/dirs the work must touch.
}

// HasIncompleteTodos returns true if there are any non-completed todos.
func HasIncompleteTodos(todos []PlanItem) bool {
	for _, todo := range todos {
		if todo.Status != PlanItemCompleted {
			return true
		}
	}
	return false
}

type Session struct {
	ID               string
	ParentSessionID  string
	Title            string
	MessageCount     int64
	PromptTokens     int64
	CompletionTokens int64
	EstimatedUsage   bool
	SummaryMessageID string
	// SummaryCutMessageID is the first message the checkpoint left untouched.
	// Everything before it was folded into the summary; everything from it on
	// still goes to the model verbatim. Empty when a checkpoint replaced the
	// whole transcript.
	SummaryCutMessageID string
	// PrevSummaryMessageID and PrevSummaryCutMessageID hold the checkpoint
	// that was active before the current one, so undo restores it instead of
	// falling all the way back to the raw history.
	PrevSummaryMessageID    string
	PrevSummaryCutMessageID string
	Cost                    float64
	Todos                   []PlanItem
	Channel                 string
	// PermissionSkip is the session-scoped permission auto-approve
	// tri-state: nil inherits the workspace flag, non-nil forces
	// prompts off (true) or on (false) for this session only.
	PermissionSkip *bool
	// ModelOverride pins this session's large model slot, stored as
	// the serialized config.SelectedModel JSON. session stays
	// leaf-light — it cannot import config (config → shell → message
	// would cycle back through session's test consumers) — so the
	// domain type carries the raw JSON and typed conversion lives at
	// the proto/coordinator boundary. nil means the session follows
	// the shared config selection; a set value is resolved per run.
	ModelOverride json.RawMessage
	CreatedAt     int64
	UpdatedAt     int64
}

type Service interface {
	pubsub.Subscriber[Session]
	Create(ctx context.Context, title string) (Session, error)
	CreateTitleSession(ctx context.Context, parentSessionID string) (Session, error)
	CreateTaskSession(ctx context.Context, toolCallID, parentSessionID, title string) (Session, error)
	Get(ctx context.Context, id string) (Session, error)
	GetLast(ctx context.Context) (Session, error)
	List(ctx context.Context) ([]Session, error)
	Save(ctx context.Context, session Session) (Session, error)
	SetChannel(ctx context.Context, sessionID, channel string) (Session, error)
	// SetPermissionSkip persists the session's permission auto-approve
	// tri-state: nil clears the override (inherit the workspace flag),
	// non-nil forces prompts off or on for this session.
	SetPermissionSkip(ctx context.Context, sessionID string, skip *bool) (Session, error)
	// SetModelOverride persists the session's large-model override:
	// nil clears it so the session follows the shared selection. The
	// value is the serialized config.SelectedModel JSON — the caller
	// marshals; the service stores verbatim.
	SetModelOverride(ctx context.Context, sessionID string, model json.RawMessage) (Session, error)
	UpdateTitleAndUsage(ctx context.Context, sessionID, title string, promptTokens, completionTokens int64, cost float64) error
	Rename(ctx context.Context, id string, title string) error
	Delete(ctx context.Context, id string) error
	// Close stops the reclaiming of deleted sessions' space that is still
	// pending, and waits for one in progress. The database must stay open
	// until it returns.
	Close()
	MCPDisabledServers(ctx context.Context) ([]string, error)
	SetMCPServerDisabled(ctx context.Context, name string, disabled bool) error
	MCPServersEnabled(ctx context.Context) ([]string, error)
	SkillsDisabled(ctx context.Context) ([]string, error)
	SetSkillDisabled(ctx context.Context, name string, disabled, configDisabled bool) error
	SkillsEnabled(ctx context.Context) ([]string, error)

	// Agent tool session management
	CreateAgentToolSessionID(messageID, toolCallID string) string
	ParseAgentToolSessionID(sessionID string) (messageID string, toolCallID string, ok bool)
	IsAgentToolSession(sessionID string) bool
}

type service struct {
	*pubsub.Broker[Session]
	db *sql.DB
	q  *db.Queries

	// Estimated usage stays in memory so fetch-modify-save paths (e.g.,
	// updating todos or parent-session cost) do not rebuild a session from
	// SQLite and incorrectly clear the UI "~" marker.
	estimatedUsageMu sync.RWMutex
	estimatedUsage   map[string]bool

	// reclaimMu guards the fields below, which coalesce [db.Reclaim] runs.
	reclaimMu       sync.Mutex
	reclaimInterval time.Duration
	lastReclaim     time.Time
	reclaimTimer    *time.Timer
	closed          bool
}

// defaultReclaimInterval is how long deleting sessions waits between runs of
// [db.Reclaim].
const defaultReclaimInterval = 5 * time.Second

func (s *service) Create(ctx context.Context, title string) (Session, error) {
	dbSession, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		ID:    uuid.New().String(),
		Title: title,
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.Publish(pubsub.CreatedEvent, session)
	event.SessionCreated()
	return session, nil
}

func (s *service) CreateTaskSession(ctx context.Context, toolCallID, parentSessionID, title string) (Session, error) {
	dbSession, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		ID:              toolCallID,
		ParentSessionID: sql.NullString{String: parentSessionID, Valid: true},
		Title:           title,
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.Publish(pubsub.CreatedEvent, session)
	return session, nil
}

func (s *service) CreateTitleSession(ctx context.Context, parentSessionID string) (Session, error) {
	dbSession, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		ID:              "title-" + parentSessionID,
		ParentSessionID: sql.NullString{String: parentSessionID, Valid: true},
		Title:           "Generate a title",
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.Publish(pubsub.CreatedEvent, session)
	return session, nil
}

func (s *service) Delete(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	qtx := s.q.WithTx(tx)

	dbSession, err := qtx.GetSessionByID(ctx, id)
	if err != nil {
		return err
	}

	// Sub-agent sessions point at their parent without a foreign key, so
	// they have to be removed explicitly or they (and their messages and
	// file history) would stay in the database with nothing referencing
	// them.
	descendants, err := qtx.ListDescendantSessionIDs(ctx, sql.NullString{String: dbSession.ID, Valid: true})
	if err != nil {
		return fmt.Errorf("listing child sessions: %w", err)
	}
	ids := make([]string, 0, len(descendants)+1)
	ids = append(ids, dbSession.ID)
	for _, childID := range descendants {
		if childID != dbSession.ID {
			ids = append(ids, childID)
		}
	}

	for _, sessionID := range ids {
		if err = qtx.DeleteSessionMessages(ctx, sessionID); err != nil {
			return fmt.Errorf("deleting session messages: %w", err)
		}
		if err = qtx.DeleteSessionFiles(ctx, sessionID); err != nil {
			return fmt.Errorf("deleting session files: %w", err)
		}
		// The digest + its FTS shadow are derived state — a digest
		// pointing at a deleted session is a dead pointer.
		if err = qtx.DeleteSessionDigestIndex(ctx, sessionID); err != nil {
			return fmt.Errorf("deleting session digest index: %w", err)
		}
		if err = qtx.DeleteSessionDigest(ctx, sessionID); err != nil {
			return fmt.Errorf("deleting session digest: %w", err)
		}
		if err = qtx.DeleteSession(ctx, sessionID); err != nil {
			return fmt.Errorf("deleting session: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("committing transaction: %w", err)
	}

	session := s.fromDBItem(dbSession)
	for _, sessionID := range ids {
		s.clearEstimatedUsageState(sessionID)
	}
	// Every removed session is announced — the coordinator's deletion
	// watcher is what drops per-session runtime state (model pins,
	// queues, bookkeeping), and descendants need that cleanup just as
	// much as the requested parent. Descendant events carry a minimal
	// session with only the ID; consumers key on it.
	s.Publish(pubsub.DeletedEvent, session)
	for _, sessionID := range ids {
		if sessionID != session.ID {
			s.Publish(pubsub.DeletedEvent, Session{ID: sessionID})
		}
	}
	event.SessionDeleted()

	s.reclaim(ctx)
	return nil
}

// reclaim returns the space of deleted sessions to the file system. Doing
// that after every delete makes deleting many sessions slow, so a delete
// reclaims right away only when none did within the reclaim interval, and
// otherwise leaves one run for the end of that interval to cover the deletes
// in between. The rows are gone either way, so a failure to shrink the file
// is only logged.
func (s *service) reclaim(ctx context.Context) {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	if s.closed || s.reclaimTimer != nil {
		return
	}
	if wait := s.reclaimInterval - time.Since(s.lastReclaim); wait > 0 {
		s.reclaimTimer = time.AfterFunc(wait, s.reclaimLater)
		return
	}
	s.reclaimLocked(ctx)
}

func (s *service) Close() {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.closed = true
	if s.reclaimTimer != nil {
		s.reclaimTimer.Stop()
		s.reclaimTimer = nil
	}
}

func (s *service) reclaimLater() {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()

	s.reclaimTimer = nil
	if s.closed {
		return
	}
	s.reclaimLocked(context.Background())
}

func (s *service) reclaimLocked(ctx context.Context) {
	if err := db.Reclaim(ctx, s.db); err != nil {
		slog.Warn("Failed to reclaim space after deleting sessions", "error", err)
	}
	s.lastReclaim = time.Now()
}

func (s *service) Get(ctx context.Context, id string) (Session, error) {
	dbSession, err := s.q.GetSessionByID(ctx, id)
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.applyEstimatedUsageState(&session)
	return session, nil
}

func (s *service) GetLast(ctx context.Context) (Session, error) {
	dbSession, err := s.q.GetLastSession(ctx)
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.applyEstimatedUsageState(&session)
	return session, nil
}

// Save persists the mutable session fields via UpdateSession. It does
// NOT write PermissionSkip or ModelOverride — those columns are
// excluded so a fetch-modify-save can't clobber a concurrent setter;
// use SetPermissionSkip/SetModelOverride for them.
func (s *service) Save(ctx context.Context, session Session) (Session, error) {
	todosJSON, err := marshalTodos(session.Todos)
	if err != nil {
		return Session{}, err
	}

	dbSession, err := s.q.UpdateSession(ctx, db.UpdateSessionParams{
		ID:               session.ID,
		Title:            session.Title,
		PromptTokens:     session.PromptTokens,
		CompletionTokens: session.CompletionTokens,
		SummaryMessageID: sql.NullString{
			String: session.SummaryMessageID,
			Valid:  session.SummaryMessageID != "",
		},
		SummaryCutMessageID: sql.NullString{
			String: session.SummaryCutMessageID,
			Valid:  session.SummaryCutMessageID != "",
		},
		PrevSummaryMessageID: sql.NullString{
			String: session.PrevSummaryMessageID,
			Valid:  session.PrevSummaryMessageID != "",
		},
		PrevSummaryCutMessageID: sql.NullString{
			String: session.PrevSummaryCutMessageID,
			Valid:  session.PrevSummaryCutMessageID != "",
		},
		Cost: session.Cost,
		Todos: sql.NullString{
			String: todosJSON,
			Valid:  todosJSON != "",
		},
	})
	if err != nil {
		return Session{}, err
	}
	estimatedUsage := session.EstimatedUsage
	s.setEstimatedUsageState(session.ID, estimatedUsage)
	session = s.fromDBItem(dbSession)
	session.EstimatedUsage = estimatedUsage
	s.Publish(pubsub.UpdatedEvent, session)
	return session, nil
}

func (s *service) SetChannel(ctx context.Context, sessionID, channel string) (Session, error) {
	dbSession, err := s.q.SetSessionChannel(ctx, db.SetSessionChannelParams{
		ID: sessionID,
		Channel: sql.NullString{
			String: channel,
			Valid:  channel != "",
		},
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.applyEstimatedUsageState(&session)
	s.Publish(pubsub.UpdatedEvent, session)
	return session, nil
}

// SetPermissionSkip persists the session's permission auto-approve
// tri-state without touching other fields.
func (s *service) SetPermissionSkip(ctx context.Context, sessionID string, skip *bool) (Session, error) {
	var col sql.NullInt64
	if skip != nil {
		var v int64
		if *skip {
			v = 1
		}
		col = sql.NullInt64{Int64: v, Valid: true}
	}
	dbSession, err := s.q.SetSessionPermissionSkip(ctx, db.SetSessionPermissionSkipParams{
		PermissionSkip: col,
		ID:             sessionID,
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.applyEstimatedUsageState(&session)
	s.Publish(pubsub.UpdatedEvent, session)
	return session, nil
}

// SetModelOverride persists the session's large-model override as JSON,
// or clears it when model is nil or empty. The value is stored
// verbatim — callers marshal the typed selection.
//
// Callers must go through backend.SetSessionModel rather than calling
// this directly: the coordinator negative-caches "no override" per
// session, and a write that bypasses it leaves that cached verdict
// stale until restart.
func (s *service) SetModelOverride(ctx context.Context, sessionID string, model json.RawMessage) (Session, error) {
	var col sql.NullString
	if len(model) > 0 {
		col = sql.NullString{String: string(model), Valid: true}
	}
	dbSession, err := s.q.SetSessionModelOverride(ctx, db.SetSessionModelOverrideParams{
		ModelOverride: col,
		ID:            sessionID,
	})
	if err != nil {
		return Session{}, err
	}
	session := s.fromDBItem(dbSession)
	s.applyEstimatedUsageState(&session)
	s.Publish(pubsub.UpdatedEvent, session)
	return session, nil
}

// UpdateTitleAndUsage updates only the title and usage fields atomically.
// This is safer than fetching, modifying, and saving the entire session.
func (s *service) UpdateTitleAndUsage(ctx context.Context, sessionID, title string, promptTokens, completionTokens int64, cost float64) error {
	if err := s.q.UpdateSessionTitleAndUsage(ctx, db.UpdateSessionTitleAndUsageParams{
		ID:               sessionID,
		Title:            title,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		Cost:             cost,
	}); err != nil {
		return err
	}
	s.publishSessionUpdate(ctx, sessionID)
	return nil
}

// Rename updates only the title of a session without touching updated_at or
// usage fields.
func (s *service) Rename(ctx context.Context, id string, title string) error {
	if err := s.q.RenameSession(ctx, db.RenameSessionParams{
		ID:    id,
		Title: title,
	}); err != nil {
		return err
	}
	s.publishSessionUpdate(ctx, id)
	return nil
}

func (s *service) List(ctx context.Context) ([]Session, error) {
	dbSessions, err := s.q.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	sessions := make([]Session, len(dbSessions))
	for i, dbSession := range dbSessions {
		sessions[i] = s.fromDBItem(dbSession)
		s.applyEstimatedUsageState(&sessions[i])
	}
	return sessions, nil
}

// publishSessionUpdate re-fetches a session and publishes an UpdatedEvent so
// that UI subscribers reflect title or usage changes.
func (s *service) publishSessionUpdate(ctx context.Context, sessionID string) {
	session, err := s.Get(ctx, sessionID)
	if err != nil {
		slog.Error("Failed to re-fetch session for event publish", "error", err, "sessionID", sessionID)
		return
	}
	s.Publish(pubsub.UpdatedEvent, session)
}

func (s *service) applyEstimatedUsageState(session *Session) {
	s.estimatedUsageMu.RLock()
	session.EstimatedUsage = s.estimatedUsage[session.ID]
	s.estimatedUsageMu.RUnlock()
}

func (s *service) setEstimatedUsageState(sessionID string, estimatedUsage bool) {
	s.estimatedUsageMu.Lock()
	defer s.estimatedUsageMu.Unlock()
	if estimatedUsage {
		s.estimatedUsage[sessionID] = true
		return
	}
	delete(s.estimatedUsage, sessionID)
}

func (s *service) clearEstimatedUsageState(sessionID string) {
	s.estimatedUsageMu.Lock()
	delete(s.estimatedUsage, sessionID)
	s.estimatedUsageMu.Unlock()
}

func (s *service) fromDBItem(item db.Session) Session {
	todos, err := unmarshalTodos(item.Todos.String)
	if err != nil {
		slog.Error("Failed to unmarshal todos", "session_id", item.ID, "error", err)
	}
	var permissionSkip *bool
	if item.PermissionSkip.Valid {
		v := item.PermissionSkip.Int64 != 0
		permissionSkip = &v
	}
	var modelOverride json.RawMessage
	if item.ModelOverride.Valid && item.ModelOverride.String != "" {
		modelOverride = json.RawMessage(item.ModelOverride.String)
	}
	return Session{
		ID:               item.ID,
		ParentSessionID:  item.ParentSessionID.String,
		Title:            item.Title,
		MessageCount:     item.MessageCount,
		PromptTokens:     item.PromptTokens,
		CompletionTokens: item.CompletionTokens,
		SummaryMessageID: item.SummaryMessageID.String,
		// Deliberately not the column name: keep the domain field adjacent to
		// the checkpoint it belongs to.
		SummaryCutMessageID:     item.SummaryCutMessageID.String,
		PrevSummaryMessageID:    item.PrevSummaryMessageID.String,
		PrevSummaryCutMessageID: item.PrevSummaryCutMessageID.String,
		Cost:                    item.Cost,
		Todos:                   todos,
		Channel:                 item.Channel.String,
		PermissionSkip:          permissionSkip,
		ModelOverride:           modelOverride,
		CreatedAt:               item.CreatedAt,
		UpdatedAt:               item.UpdatedAt,
	}
}

func marshalTodos(todos []PlanItem) (string, error) {
	if len(todos) == 0 {
		return "", nil
	}
	data, err := json.Marshal(todos)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalTodos(data string) ([]PlanItem, error) {
	if data == "" {
		return []PlanItem{}, nil
	}
	var todos []PlanItem
	if err := json.Unmarshal([]byte(data), &todos); err != nil {
		return []PlanItem{}, err
	}
	MintPlanItemIDs(todos)
	return todos, nil
}

// MintPlanItemIDs is the legacy shim: rows written before PlanItem
// carried IDs read with the field empty, and the same deterministic
// minting the write path uses fills them so every read agrees —
// stored rows and wire-converted rows alike. Duplicate legacy
// content collides on the same hash — the ordinal suffix keeps IDs
// unique without breaking determinism.
func MintPlanItemIDs(todos []PlanItem) {
	// Two passes: stored IDs all land in `seen` before any minting,
	// so a minted base can never collide with a stored ID that only
	// appears later in the list.
	seen := map[string]int{}
	for i := range todos {
		if todos[i].ID != "" {
			seen[todos[i].ID]++
		}
	}
	baseN := map[string]int{}
	for i := range todos {
		if todos[i].ID != "" {
			continue
		}
		base := MintPlanItemID(todos[i].Key, todos[i].Content)
		id := base
		// Identical legacy rows mint the same base — suffix from a
		// per-base counter, and skip suffixes a stored row already
		// holds, so every minted ID is unique within the list.
		for seen[id] > 0 {
			baseN[base]++
			id = fmt.Sprintf("%s#%d", base, baseN[base])
		}
		seen[id]++
		todos[i].ID = id
	}
}

// PlanKeyByID maps minted item IDs back to their model-authored keys
// so dependency edges render as keys, not internal IDs.
func PlanKeyByID(items []PlanItem) map[string]string {
	m := make(map[string]string, len(items))
	for _, it := range items {
		if it.ID != "" && it.Key != "" {
			m[it.ID] = it.Key
		}
	}
	return m
}

// FormatPlanItemLine renders one plan item for model-facing
// surfaces — <open_todos>, the compaction summary prompt, and plan
// notebook entries — with its authoring handle intact: key,
// dependency edges as keys where they resolve, and bound evidence.
// Keeping the typed fields visible in context prevents a compaction
// from degrading the plan into a bare, self-reported list.
func FormatPlanItemLine(t PlanItem, keyByID map[string]string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "- [%s] %s", t.Status, t.Content)
	var attrs []string
	if t.Key != "" {
		attrs = append(attrs, "key: "+t.Key)
	}
	if len(t.DependsOn) > 0 {
		names := make([]string, 0, len(t.DependsOn))
		for _, dep := range t.DependsOn {
			if k := keyByID[dep]; k != "" {
				names = append(names, k)
			} else {
				names = append(names, dep)
			}
		}
		attrs = append(attrs, "depends_on: "+strings.Join(names, ", "))
	}
	if len(t.EvidenceChecks) > 0 {
		attrs = append(attrs, "checks: "+strings.Join(t.EvidenceChecks, ", "))
	}
	if len(t.EvidencePaths) > 0 {
		attrs = append(attrs, "paths: "+strings.Join(t.EvidencePaths, ", "))
	}
	if len(attrs) > 0 {
		sb.WriteString(" (" + strings.Join(attrs, "; ") + ")")
	}
	return sb.String()
}

// MCPDisabledServers returns the MCP servers disabled for this
// repository. The database is scoped to the project, so the override set
// is shared by every session in the repository, including subagent
// sessions. New repositories start empty and follow the config.
func (s *service) MCPDisabledServers(ctx context.Context) ([]string, error) {
	return s.q.ListMCPDisabledServers(ctx)
}

// SetMCPServerDisabled adds or removes a repository-scoped MCP override.
// Enabling a config-disabled server also records an enabled override so the
// runtime start survives a restart; the override is removed when the server
// is disabled again.
func (s *service) SetMCPServerDisabled(ctx context.Context, name string, disabled bool) error {
	var err error
	if disabled {
		err = s.q.InsertMCPDisabledServer(ctx, name)
	} else {
		err = s.q.DeleteMCPDisabledServer(ctx, name)
	}
	if err != nil {
		return err
	}
	if disabled {
		return s.q.DeleteMCPEnabledServer(ctx, name)
	}
	return s.q.InsertMCPEnabledServer(ctx, name)
}

// MCPServersEnabled returns the MCP servers with a repository-scoped
// enabled override: config-disabled servers the user enabled for this
// repository. Startup force-starts them so the override survives restarts.
func (s *service) MCPServersEnabled(ctx context.Context) ([]string, error) {
	return s.q.ListMCPEnabledServers(ctx)
}

// HasMCPOverride reports whether the named MCP server has a
// repository-scoped override, which takes precedence over the config.
func HasMCPOverride(ctx context.Context, s Service, name string) (bool, error) {
	disabled, err := s.MCPDisabledServers(ctx)
	if err != nil {
		return false, err
	}
	enabled, err := s.MCPServersEnabled(ctx)
	if err != nil {
		return false, err
	}
	return slices.Contains(disabled, name) || slices.Contains(enabled, name), nil
}

// SkillsDisabled returns the skills disabled for this repository.
// Same semantics as MCPDisabledServers: project-scoped, shared by every
// session in the repository.
func (s *service) SkillsDisabled(ctx context.Context) ([]string, error) {
	return s.q.ListSkillsDisabled(ctx)
}

// SetSkillDisabled adds or removes a repository-scoped skill override.
// Enabling a config-disabled skill records an enabled override so it
// stays enabled across restarts. Enabling a skill the config does not
// disable records none, so a later config disable still applies here.
func (s *service) SetSkillDisabled(ctx context.Context, name string, disabled, configDisabled bool) error {
	var err error
	if disabled {
		err = s.q.InsertSkillsDisabled(ctx, name)
	} else {
		err = s.q.DeleteSkillsDisabled(ctx, name)
	}
	if err != nil {
		return err
	}
	if !disabled && configDisabled {
		return s.q.InsertSkillsEnabled(ctx, name)
	}
	return s.q.DeleteSkillsEnabled(ctx, name)
}

// SkillsEnabled returns the skills with a repository-scoped enabled
// override: config-disabled skills the user enabled for this repository.
func (s *service) SkillsEnabled(ctx context.Context) ([]string, error) {
	return s.q.ListSkillsEnabled(ctx)
}

// ListSkillOverrides reads the repository-scoped skill toggle overrides
// straight from the database, for callers that need them before the
// session service exists (skills discovery at workspace startup). An
// error on either side leaves both overrides empty: partial data could
// contradict itself.
func ListSkillOverrides(ctx context.Context, conn *sql.DB) (disabled, enabled []string, err error) {
	q := db.New(conn)
	if disabled, err = q.ListSkillsDisabled(ctx); err != nil {
		return nil, nil, err
	}
	if enabled, err = q.ListSkillsEnabled(ctx); err != nil {
		return nil, nil, err
	}
	return disabled, enabled, nil
}

func NewService(q *db.Queries, conn *sql.DB) Service {
	broker := pubsub.NewBroker[Session]()
	return &service{
		Broker:         broker,
		db:             conn,
		q:              q,
		estimatedUsage: make(map[string]bool),

		reclaimInterval: defaultReclaimInterval,
	}
}

// CreateAgentToolSessionID creates a session ID for agent tool sessions using the format "messageID$$toolCallID"
func (s *service) CreateAgentToolSessionID(messageID, toolCallID string) string {
	return fmt.Sprintf("%s$$%s", messageID, toolCallID)
}

// ParseAgentToolSessionID parses an agent tool session ID into its components
func (s *service) ParseAgentToolSessionID(sessionID string) (messageID string, toolCallID string, ok bool) {
	parts := strings.Split(sessionID, "$$")
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// IsAgentToolSession checks if a session ID follows the agent tool session format
func (s *service) IsAgentToolSession(sessionID string) bool {
	_, _, ok := s.ParseAgentToolSessionID(sessionID)
	return ok
}
