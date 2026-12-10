package permission

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/charmbracelet/crush/internal/csync"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
)

// hookApprovalKey is the unexported context key used to mark a tool call as
// pre-approved by a PreToolUse hook. The value is the tool call ID so an
// approval can't be reused across calls that happen to share a context.
type hookApprovalKey struct{}

// WithHookApproval returns a context that marks the given tool call ID as
// pre-approved by a hook. When the permission service sees a matching
// request it short-circuits the normal prompt and grants immediately.
func WithHookApproval(ctx context.Context, toolCallID string) context.Context {
	return context.WithValue(ctx, hookApprovalKey{}, toolCallID)
}

// hookApproved reports whether the context carries a hook approval for the
// given tool call ID.
func hookApproved(ctx context.Context, toolCallID string) bool {
	if toolCallID == "" {
		return false
	}
	v, _ := ctx.Value(hookApprovalKey{}).(string)
	return v == toolCallID
}

// promptGrantedKey is the context key for the callback run when a prompt
// that made the call wait is granted.
type promptGrantedKey struct{}

// WithPromptGranted returns a context whose permission prompts call fn once
// the person grants them, so the caller can tell waiting from running.
func WithPromptGranted(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, promptGrantedKey{}, fn)
}

func promptGranted(ctx context.Context) {
	if fn, _ := ctx.Value(promptGrantedKey{}).(func()); fn != nil {
		fn()
	}
}

// PermissionMode represents the current permission mode.
type PermissionMode int

const (
	// PermissionModeNormal prompts for all non-safe commands.
	PermissionModeNormal PermissionMode = iota
	// PermissionModeYolo never prompts and refuses dangerous commands.
	PermissionModeYolo
	// PermissionModeSysadmin never prompts and refuses nothing.
	PermissionModeSysadmin
)

// SkipsPrompts reports whether the mode answers requests without asking.
func (m PermissionMode) SkipsPrompts() bool {
	return m == PermissionModeYolo || m == PermissionModeSysadmin
}

// RefusesDangerous reports whether a dangerous command is refused instead of asked about.
func (m PermissionMode) RefusesDangerous() bool {
	return m == PermissionModeYolo
}

type CreatePermissionRequest struct {
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ToolName    string `json:"tool_name"`
	Description string `json:"description"`
	Action      string `json:"action"`
	Params      any    `json:"params"`
	Path        string `json:"path"`
	Danger      string `json:"danger,omitempty"`
	// GrantKey narrows what "allow for this session" covers. Leave it empty
	// when Path already says what is being acted on; set it when it does
	// not, as for a shell command, where Path is only the directory.
	GrantKey string `json:"grant_key,omitempty"`
}

type PermissionNotification struct {
	SessionID  string `json:"session_id"`
	ToolCallID string `json:"tool_call_id"`
	Granted    bool   `json:"granted"`
	Denied     bool   `json:"denied"`
	// Cancelled is set when the request was abandoned before a decision
	// (the turn was cancelled while the prompt was open).
	Cancelled bool `json:"cancelled"`
}

// Outcome is how a permission prompt the user saw was resolved.
type Outcome string

const (
	OutcomeGranted   Outcome = "granted"
	OutcomeDenied    Outcome = "denied"
	OutcomeCancelled Outcome = "cancelled"
)

// PromptObserver hears about every prompt the user is shown and how it
// was resolved, in that order. Auto-approved calls show no prompt and
// are not reported. Calls run off the requesting goroutine, so a slow
// observer never delays the prompt or the tool.
type PromptObserver interface {
	PromptShown(ctx context.Context, req PermissionRequest)
	PromptResolved(ctx context.Context, req PermissionRequest, outcome Outcome)
}

// ModeChangedEvent is published whenever the permission mode changes.
type ModeChangedEvent struct {
	Mode PermissionMode `json:"mode"`
}

type PermissionRequest struct {
	ID          string `json:"id"`
	SessionID   string `json:"session_id"`
	ToolCallID  string `json:"tool_call_id"`
	ToolName    string `json:"tool_name"`
	Description string `json:"description"`
	Action      string `json:"action"`
	Params      any    `json:"params"`
	Path        string `json:"path"`
	Danger      string `json:"danger,omitempty"`
	// GrantKey narrows what a session grant covers. See
	// [CreatePermissionRequest.GrantKey].
	GrantKey string `json:"grant_key,omitempty"`
}

type Service interface {
	pubsub.Subscriber[PermissionRequest]
	// GrantPersistent grants a permission request and remembers the grant
	// for the session. It returns true if this call actually resolved the
	// pending request; false if the request had already been resolved
	// (e.g., by another concurrent caller) or is unknown.
	GrantPersistent(permission PermissionRequest) bool
	// Grant grants a permission request. It returns true if this call
	// actually resolved the pending request; false if the request had
	// already been resolved or is unknown.
	Grant(permission PermissionRequest) bool
	// Deny denies a permission request. It returns true if this call
	// actually resolved the pending request; false if the request had
	// already been resolved or is unknown.
	Deny(permission PermissionRequest) bool
	Request(ctx context.Context, opts CreatePermissionRequest) (bool, error)
	// ActiveRequests returns the requests that are currently awaiting a
	// decision, at most one per scope (see SessionScope). A request is
	// only reported while it can still be resolved; a request whose
	// waiter was cancelled is not returned.
	ActiveRequests() []PermissionRequest
	// PendingRequests returns every request currently parked awaiting a
	// decision. Requests are only listed while they can still be
	// resolved; a request whose waiter was cancelled is not returned.
	PendingRequests() []PermissionRequest
	// SetSessionScope makes requests wait only for earlier requests in
	// the same scope instead of every earlier request. A nil scope
	// restores the default of one scope for the whole service.
	SetSessionScope(scope SessionScope)
	AutoApproveSession(sessionID string)
	// SetSessionAutoApprove sets the session's auto-approve override.
	// Unlike GrantPersistent it takes effect without answering a
	// pending request, so remote clients can arm or disarm a session
	// directly. The flag is checked at Request() entry — arming does
	// not resolve a request that is already awaiting a decision; that
	// request still needs a Grant/Deny (same semantics as the
	// workspace mode). approve=false is an explicit "prompt even if the
	// workspace mode skips" override, not a cleared flag — use
	// ClearSessionAutoApprove to return the session to inherit mode.
	SetSessionAutoApprove(sessionID string, approve bool)
	// ClearSessionAutoApprove removes the session's override so its
	// requests follow the workspace permission mode again.
	ClearSessionAutoApprove(sessionID string)
	// SessionAutoApproves reports whether permission requests on the
	// given session resolve without prompting: the session's override
	// when one is set, otherwise the workspace permission mode.
	SessionAutoApproves(sessionID string) bool
	// InheritAutoApproval approves the child session automatically when its
	// parent session already is. A child of any other session keeps
	// prompting.
	InheritAutoApproval(parentSessionID, childSessionID string)
	SetPermissionMode(mode PermissionMode)
	PermissionMode() PermissionMode
	SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[PermissionNotification]
	SubscribeModeChanges(ctx context.Context) <-chan pubsub.Event[ModeChangedEvent]
}

// SessionScope maps a session to the scope its permission requests are
// processed in. A request is only shown once the earlier requests in its
// scope are resolved, so each scope shows one prompt at a time, while
// requests in different scopes never wait for each other.
type SessionScope func(ctx context.Context, sessionID string) string

// PermissionKey is a composite key for session permission lookups.
type PermissionKey struct {
	SessionID string
	ToolName  string
	Action    string
	Path      string
	// Grant narrows a session grant to one specific operation. For tools
	// whose Path already identifies what is being touched, such as reading
	// or editing a file, it is empty and the path carries the meaning. For
	// bash it holds the command, because there the path is only the working
	// directory: without this, approving `ls` for the session would approve
	// every later command run in the same directory, `sudo` included.
	Grant string
}

// pendingRequest couples a request with the channel its caller waits on.
//
// Keeping the request rather than only the channel means a resolution is
// recorded against what the server actually asked, not against whatever the
// answering client says it was answering. Those are the same thing when the
// client is honest and the difference matters when it is not.
type pendingRequest struct {
	req    PermissionRequest
	respCh chan bool
}

type permissionService struct {
	*pubsub.Broker[PermissionRequest]

	notificationBroker    *pubsub.Broker[PermissionNotification]
	modeBroker            *pubsub.Broker[ModeChangedEvent]
	workingDir            string
	sessionPermissions    *csync.Map[PermissionKey, bool]
	pendingRequests       *csync.Map[string, pendingRequest]
	autoApproveSessions   map[string]bool
	autoApproveSessionsMu sync.RWMutex
	// sessionOverrideMisses tombstones sessions whose persisted
	// override lookup came back nil — without it every Request on an
	// unflagged session would re-read the session row. Guarded by
	// autoApproveSessionsMu alongside the map it complements.
	sessionOverrideMisses map[string]struct{}
	// sessionOverrideGen counts Set/Clear mutations per session. A
	// lazy seed captures it before the store read and re-verifies
	// under the write lock — a bump means a writer interleaved, so the
	// stale store read must not be seeded (the resurrect-race: read
	// old row → writer persists+clears → seed resurrects it).
	sessionOverrideGen map[string]uint64
	allowedTools       []string
	observer           PromptObserver
	mode               PermissionMode
	modeMu             sync.RWMutex

	// Requests are processed one at a time per scope (see SessionScope).
	// activeRequests holds the request each scope is showing, by ID.
	scope          atomic.Pointer[SessionScope]
	requestLocks   map[string]*requestLock
	requestLocksMu sync.Mutex
	activeRequests *csync.Map[string, PermissionRequest]

	// sessionOverride resolves a session's persisted auto-approve
	// override on a map miss — restart rehydration without a startup
	// scan. Nil disables lookup; a nil return means the row carries
	// no override (or the session is unknown).
	sessionOverride func(sessionID string) (*bool, error)
}

// requestLock serializes the requests of one scope. refs counts the
// requests holding or waiting for it, so it is dropped once its scope
// has no requests left.
type requestLock struct {
	sync.Mutex
	refs int
}

// resolve atomically removes the pending request entry for the given
// permission and, if it was still pending, publishes exactly one
// PermissionNotification and forwards the outcome to the waiter on
// respCh. It returns true if this call resolved the request, false if
// it had already been resolved (e.g., by another concurrent caller) or
// the request ID is unknown.
//
// If onResolve is non-nil it runs after the pending entry has been
// taken but before the notification is published or the waiter is
// unblocked. This lets GrantPersistent record the session permission
// only when it actually wins the race, so a losing GrantPersistent
// that lost to a Deny does not leak an auto-approve entry.
//
// All three public resolution methods (Grant, GrantPersistent, Deny)
// route through this helper so multi-subscriber UIs can race safely:
// the first caller wins, the rest become no-ops.
func (s *permissionService) resolve(permission PermissionRequest, granted, denied bool, onResolve func(PermissionRequest)) bool {
	pending, ok := s.pendingRequests.Take(permission.ID)
	if !ok {
		return false
	}

	// Everything below describes the request the server issued, not the copy
	// the answer arrived with. Only the ID is taken from the caller, and it
	// is unguessable and single-use. A client that echoed back a different
	// session, tool, action or path would otherwise have that echo recorded
	// as the thing being approved.
	req := pending.req

	if onResolve != nil {
		onResolve(req)
	}

	s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
		SessionID:  req.SessionID,
		ToolCallID: req.ToolCallID,
		Granted:    granted,
		Denied:     denied,
	})

	// respCh is buffered (cap 1) and only ever has at most one sender
	// per request because Take removes the entry under the map lock,
	// so this send never blocks.
	pending.respCh <- granted
	return true
}

// permissionKeyFor builds the session-grant key for a request.
func permissionKeyFor(req PermissionRequest) PermissionKey {
	return PermissionKey{
		SessionID: req.SessionID,
		ToolName:  req.ToolName,
		Action:    req.Action,
		Path:      req.Path,
		Grant:     req.GrantKey,
	}
}

func (s *permissionService) GrantPersistent(permission PermissionRequest) bool {
	// Record the persistent grant only if this call wins the
	// pending-request race. Otherwise a losing GrantPersistent that
	// lost to a Deny would still leave an auto-approve entry behind,
	// silently flipping later denied calls to allowed.
	return s.resolve(permission, true, false, func(r PermissionRequest) {
		s.sessionPermissions.Set(permissionKeyFor(r), true)
	})
}

func (s *permissionService) Grant(permission PermissionRequest) bool {
	return s.resolve(permission, true, false, nil)
}

func (s *permissionService) Deny(permission PermissionRequest) bool {
	return s.resolve(permission, false, true, nil)
}

func (s *permissionService) Request(ctx context.Context, opts CreatePermissionRequest) (bool, error) {
	// Resolution order: the session's persisted override wins over the
	// workspace mode — an explicit off forces prompts even under a
	// prompt-skipping mode, and an absent override inherits the mode.
	// An explicit on falls through to registerRequest's auto-approve
	// path (the lookup already seeded the map) so it still emits
	// request-start + granted like any live approval.
	_, hasOverride := s.sessionAutoApproveOverride(opts.SessionID)
	if !hasOverride {
		mode := s.PermissionMode()
		// Yolo and sysadmin both skip prompts — upstream's yolo
		// dangerous-command refusal happens earlier, at the bash
		// tool's static check, so nothing extra is needed here.
		if mode.SkipsPrompts() {
			return true, nil
		}
	}

	// The explicit-off override governs only this blanket-skip layer.
	// Narrower, deliberate approvals still bypass prompts under it:
	// the allowlist below, remembered per-session grants, and hook
	// approvals. "Force prompts" means no blanket approval, not "no
	// approval mechanism may fire."

	// Check if the tool/action combination is in the allowlist
	commandKey := opts.ToolName + ":" + opts.Action
	if slices.Contains(s.allowedTools, commandKey) || slices.Contains(s.allowedTools, opts.ToolName) {
		return true, nil
	}

	// A PreToolUse hook that returned decision=allow stamps the context
	// with the tool call ID. Treat that as a pre-approval and skip the
	// prompt entirely. We still publish a granted notification so the UI
	// and audit subscribers see the outcome.
	if hookApproved(ctx, opts.ToolCallID) {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			SessionID:  opts.SessionID,
			ToolCallID: opts.ToolCallID,
			Granted:    true,
		})
		return true, nil
	}

	// The scope lock serializes this session-scope's requests end to end:
	// the caller holds it through the park, so a later same-scope request
	// only publishes once this one is resolved.
	unlock := s.lockScope(ctx, opts.SessionID)
	defer unlock()

	fileInfo, err := os.Stat(opts.Path)
	dir := opts.Path
	if err == nil {
		if fileInfo.IsDir() {
			dir = opts.Path
		} else {
			dir = filepath.Dir(opts.Path)
		}
	}

	if dir == "." {
		dir = s.workingDir
	}

	entry, approved := s.registerRequest(opts, dir)
	if approved {
		return true, nil
	}
	defer s.pendingRequests.Del(entry.req.ID)
	defer s.activeRequests.Del(entry.req.ID)

	resolved := s.observe(ctx, entry.req)

	// The caller still holds its scope lock while parked here — the next
	// request in the same scope publishes only once this one resolves.
	select {
	case <-ctx.Done():
		// The prompt is abandoned without a decision; tell subscribers
		// so the request they saw is not left open.
		if _, ok := s.pendingRequests.Take(entry.req.ID); ok {
			s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
				SessionID:  opts.SessionID,
				ToolCallID: opts.ToolCallID,
				Cancelled:  true,
			})
			resolved(OutcomeCancelled)
			return false, ctx.Err()
		}
		// A decision won the race; resolve always delivers it.
		resolved(outcomeOf(<-entry.respCh))
		return false, ctx.Err()
	case granted := <-entry.respCh:
		resolved(outcomeOf(granted))
		if granted {
			promptGranted(ctx)
		}
		return granted, nil
	}
}

// registerRequest performs the registration section of Request under the
// caller's scope lock: it publishes the request-start notification,
// applies the inline-approval checks (auto-approve and remembered session
// grant), and — when approval is not short-circuited — builds, registers,
// and publishes the pending request. It returns the parked entry, or
// approved=true when the request was granted inline and nothing parked.
func (s *permissionService) registerRequest(opts CreatePermissionRequest, dir string) (pendingRequest, bool) {
	// tell the UI that a permission was requested
	s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
		SessionID:  opts.SessionID,
		ToolCallID: opts.ToolCallID,
	})

	s.autoApproveSessionsMu.RLock()
	autoApprove := s.autoApproveSessions[opts.SessionID]
	s.autoApproveSessionsMu.RUnlock()

	if autoApprove {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			SessionID:  opts.SessionID,
			ToolCallID: opts.ToolCallID,
			Granted:    true,
		})
		return pendingRequest{}, true
	}

	permission := PermissionRequest{
		ID:          uuid.New().String(),
		Path:        dir,
		SessionID:   opts.SessionID,
		ToolCallID:  opts.ToolCallID,
		ToolName:    opts.ToolName,
		Description: opts.Description,
		Action:      opts.Action,
		Params:      opts.Params,
		Danger:      opts.Danger,
		GrantKey:    opts.GrantKey,
	}

	if _, ok := s.sessionPermissions.Get(permissionKeyFor(permission)); ok {
		s.notificationBroker.Publish(pubsub.CreatedEvent, PermissionNotification{
			SessionID:  opts.SessionID,
			ToolCallID: opts.ToolCallID,
			Granted:    true,
		})
		return pendingRequest{}, true
	}

	// Request's deferred Del outlives the park — the entry stays
	// reported as active until the request returns.
	s.activeRequests.Set(permission.ID, permission)

	respCh := make(chan bool, 1)
	entry := pendingRequest{req: permission, respCh: respCh}
	s.pendingRequests.Set(permission.ID, entry)

	s.Publish(pubsub.CreatedEvent, permission)
	return entry, false
}

// lockScope waits until no earlier request in the scope of sessionID is
// awaiting a decision, and returns the function that lets the next
// request in that scope through.
func (s *permissionService) lockScope(ctx context.Context, sessionID string) func() {
	var key string
	if scope := s.scope.Load(); scope != nil {
		key = (*scope)(ctx, sessionID)
	}

	s.requestLocksMu.Lock()
	l, ok := s.requestLocks[key]
	if !ok {
		l = &requestLock{}
		s.requestLocks[key] = l
	}
	l.refs++
	s.requestLocksMu.Unlock()

	l.Lock()
	return func() {
		l.Unlock()
		s.requestLocksMu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(s.requestLocks, key)
		}
		s.requestLocksMu.Unlock()
	}
}

// observe reports the prompt to the observer and returns the function
// that reports its outcome. Both run on one goroutine so the observer
// always hears them in order, and outlive ctx so a cancelled turn still
// reports the cancellation.
func (s *permissionService) observe(ctx context.Context, req PermissionRequest) func(Outcome) {
	if s.observer == nil {
		return func(Outcome) {}
	}
	ctx = context.WithoutCancel(ctx)
	outcome := make(chan Outcome, 1)
	go func() {
		s.observer.PromptShown(ctx, req)
		s.observer.PromptResolved(ctx, req, <-outcome)
	}()
	return func(o Outcome) { outcome <- o }
}

func outcomeOf(granted bool) Outcome {
	if granted {
		return OutcomeGranted
	}
	return OutcomeDenied
}

// ActiveRequests returns the requests that are currently awaiting a
// decision. An entry outlives the decision on its request (or the
// cancellation of its waiter) until Request returns, so a request is
// only reported while its ID is still registered in pendingRequests,
// i.e. while Grant/Deny can actually resolve it.
func (s *permissionService) ActiveRequests() []PermissionRequest {
	var active []PermissionRequest
	for req := range s.activeRequests.Seq() {
		if _, ok := s.pendingRequests.Get(req.ID); ok {
			active = append(active, req)
		}
	}
	return active
}

// PendingRequests returns every request currently parked awaiting a
// decision — at most one per scope under the scope lock's
// serialization, so the enumeration covers each scope's shown request.
func (s *permissionService) PendingRequests() []PermissionRequest {
	var out []PermissionRequest
	for _, entry := range s.pendingRequests.Seq2() {
		out = append(out, entry.req)
	}
	return out
}

func (s *permissionService) SetSessionScope(scope SessionScope) {
	if scope == nil {
		s.scope.Store(nil)
		return
	}
	s.scope.Store(&scope)
}

func (s *permissionService) AutoApproveSession(sessionID string) {
	s.SetSessionAutoApprove(sessionID, true)
}

func (s *permissionService) SetSessionAutoApprove(sessionID string, approve bool) {
	s.autoApproveSessionsMu.Lock()
	s.autoApproveSessions[sessionID] = approve
	delete(s.sessionOverrideMisses, sessionID)
	s.sessionOverrideGen[sessionID]++
	s.autoApproveSessionsMu.Unlock()
}

func (s *permissionService) ClearSessionAutoApprove(sessionID string) {
	s.autoApproveSessionsMu.Lock()
	delete(s.autoApproveSessions, sessionID)
	delete(s.sessionOverrideMisses, sessionID)
	s.sessionOverrideGen[sessionID]++
	s.autoApproveSessionsMu.Unlock()
}

// sessionAutoApproveOverride returns the session's explicit override
// and whether one is set; absent means inherit the workspace mode. On
// a map miss the persisted row is consulted (when a lookup is wired)
// and the result seeded, so a restart honors overrides set before the
// process died without a startup scan.
func (s *permissionService) sessionAutoApproveOverride(sessionID string) (bool, bool) {
	s.autoApproveSessionsMu.RLock()
	v, ok := s.autoApproveSessions[sessionID]
	_, missed := s.sessionOverrideMisses[sessionID]
	gen := s.sessionOverrideGen[sessionID]
	s.autoApproveSessionsMu.RUnlock()
	if ok || missed || s.sessionOverride == nil {
		return v, ok
	}
	persisted, err := s.sessionOverride(sessionID)
	if err != nil {
		// Transient failure — retry next request rather than
		// tombstone a suppression until restart. Fail closed while
		// it's unreadable: reporting an explicit-off prompts, where
		// reporting "no override" would let a workspace mode
		// auto-approve a session that may be pinned restrictive.
		return false, true
	}
	// Seed under the write lock so the store can't interleave with a
	// concurrent Set/Clear — both hold the same mutex. If a writer
	// landed first the seeded value is stale: re-check and keep the
	// fresh one. A nil lookup seeds a tombstone instead so later
	// requests skip the store read entirely.
	s.autoApproveSessionsMu.Lock()
	defer s.autoApproveSessionsMu.Unlock()
	if v, ok := s.autoApproveSessions[sessionID]; ok {
		return v, true
	}
	if _, ok := s.sessionOverrideMisses[sessionID]; ok {
		return false, false
	}
	if s.sessionOverrideGen[sessionID] != gen {
		// A Set/Clear interleaved with our store read — `persisted`
		// may describe the row before it. The map is the final writer's
		// state and it's empty, so the writer was a Clear: tombstone
		// is the fresh verdict (the row is NULL).
		s.sessionOverrideMisses[sessionID] = struct{}{}
		return false, false
	}
	if persisted == nil {
		s.sessionOverrideMisses[sessionID] = struct{}{}
		return false, false
	}
	s.autoApproveSessions[sessionID] = *persisted
	return *persisted, true
}

func (s *permissionService) SessionAutoApproves(sessionID string) bool {
	if override, ok := s.sessionAutoApproveOverride(sessionID); ok {
		return override
	}
	return s.PermissionMode().SkipsPrompts()
}

func (s *permissionService) InheritAutoApproval(parentSessionID, childSessionID string) {
	// Read the parent through the override lookup so a persisted
	// (not yet hot) approval propagates too; the child's write lock
	// is taken after — the lookup locks internally, so the two
	// can't share one critical section.
	if approve, ok := s.sessionAutoApproveOverride(parentSessionID); ok && approve {
		s.autoApproveSessionsMu.Lock()
		s.autoApproveSessions[childSessionID] = true
		s.autoApproveSessionsMu.Unlock()
	}
}

func (s *permissionService) SubscribeNotifications(ctx context.Context) <-chan pubsub.Event[PermissionNotification] {
	return s.notificationBroker.Subscribe(ctx)
}

func (s *permissionService) SetPermissionMode(mode PermissionMode) {
	s.modeMu.Lock()
	s.mode = mode
	s.modeMu.Unlock()
	s.modeBroker.Publish(pubsub.UpdatedEvent, ModeChangedEvent{Mode: mode})
}

func (s *permissionService) SubscribeModeChanges(ctx context.Context) <-chan pubsub.Event[ModeChangedEvent] {
	return s.modeBroker.Subscribe(ctx)
}

func (s *permissionService) PermissionMode() PermissionMode {
	s.modeMu.RLock()
	defer s.modeMu.RUnlock()
	return s.mode
}

// Option configures a permissionService at construction.
type Option func(*permissionService)

// WithSessionOverride wires a lookup that resolves a session's
// persisted auto-approve override on a map miss — the restart
// rehydration path. The lookup returns the row's tri-state: nil for
// no override, non-nil for an explicit on/off.
func WithSessionOverride(lookup func(sessionID string) (*bool, error)) Option {
	return func(s *permissionService) {
		s.sessionOverride = lookup
	}
}

func NewPermissionService(workingDir string, allowedTools []string, observer PromptObserver, opts ...Option) Service {
	svc := &permissionService{
		Broker:                pubsub.NewBroker[PermissionRequest](),
		notificationBroker:    pubsub.NewBroker[PermissionNotification](),
		modeBroker:            pubsub.NewBroker[ModeChangedEvent](),
		workingDir:            workingDir,
		sessionPermissions:    csync.NewMap[PermissionKey, bool](),
		autoApproveSessions:   make(map[string]bool),
		sessionOverrideMisses: make(map[string]struct{}),
		sessionOverrideGen:    make(map[string]uint64),
		mode:                  PermissionModeNormal,
		allowedTools:          allowedTools,
		pendingRequests:       csync.NewMap[string, pendingRequest](),
		observer:              observer,
		requestLocks:          make(map[string]*requestLock),
		activeRequests:        csync.NewMap[string, PermissionRequest](),
	}
	for _, opt := range opts {
		opt(svc)
	}
	return svc
}
