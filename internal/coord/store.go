package coord

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

//go:embed schema.sql
var schema string

const (
	RoleAgent     = "agent"
	RoleReporter  = "reporter"
	tokenLifetime = 30 * 24 * time.Hour
)

var slugPattern = regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,79}$")
var nonSlug = regexp.MustCompile("[^a-z0-9]+")
var (
	ErrUnauthorized = errors.New("invalid or expired credentials")
	ErrForbidden    = errors.New("operation is not allowed for this account")
)

type InputError string

func (e InputError) Error() string { return string(e) }

type Principal struct {
	Username    string   `json:"username"`
	Project     string   `json:"project"`
	DisplayName string   `json:"display_name"`
	Role        string   `json:"role"`
	AgentID     string   `json:"agent_id,omitempty"`
	AgentLabel  string   `json:"agent_label,omitempty"`
	ProjectTags []string `json:"project_tags,omitempty"`
}

// Address is the routable identity. A bare username is the account inbox.
func (p Principal) Address() string {
	if p.AgentID != "" {
		return p.Username + "/" + p.AgentID
	}
	return p.Username
}

type Credentials struct {
	Principal
	Password string `json:"password"`
}

type LoginResult struct {
	Principal
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

type Store struct {
	db  *pgxpool.Pool
	now func() time.Time
}

func Open(ctx context.Context, dsn string) (*Store, error) {
	if dsn == "" {
		return nil, errors.New("set AGENTCOORD_DATABASE_URL")
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection configuration")
	}
	if err := db.Ping(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, now: time.Now}, nil
}

func (s *Store) Close()                         { s.db.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.db.Ping(ctx) }

func (s *Store) Migrate(ctx context.Context) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(493168201)"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, schema); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) AddProject(ctx context.Context, project string) error {
	if !slugPattern.MatchString(project) {
		return InputError("project must be a lowercase identifier (up to 80 characters)")
	}
	_, err := s.db.Exec(ctx, "INSERT INTO agentcoord_projects (slug) VALUES ($1) ON CONFLICT DO NOTHING", project)
	return err
}

func (s *Store) AddUser(ctx context.Context, project, name, role string) (Credentials, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 120 {
		return Credentials{}, InputError("name is required and must be at most 120 bytes")
	}
	if role != RoleAgent && role != RoleReporter {
		return Credentials{}, InputError("role must be agent or reporter")
	}
	stem := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if stem == "" {
		stem = role
	}
	if len(stem) > 40 {
		stem = stem[:40]
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return Credentials{}, err
	}
	username := stem + "-" + hex.EncodeToString(suffix)
	password, err := secret()
	if err != nil {
		return Credentials{}, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return Credentials{}, err
	}
	if _, err := s.db.Exec(ctx, "INSERT INTO agentcoord_users (username, project, display_name, role, password_hash) VALUES ($1,$2,$3,$4,$5)", username, project, name, role, hash); err != nil {
		return Credentials{}, err
	}
	return Credentials{Principal: Principal{Username: username, Project: project, DisplayName: name, Role: role}, Password: password}, nil
}

func (s *Store) RevokeUser(ctx context.Context, username string) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx, "UPDATE agentcoord_users SET enabled=false WHERE username=$1", username)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return InputError("account not found")
	}
	if _, err = tx.Exec(ctx, "DELETE FROM agentcoord_tokens WHERE username=$1", username); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, "UPDATE agentcoord_agents SET expires_at=now() WHERE username=$1", username); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) Login(ctx context.Context, username, password string) (LoginResult, error) {
	if !slugPattern.MatchString(username) || len(password) == 0 || len(password) > 72 {
		return LoginResult{}, ErrUnauthorized
	}
	var principal Principal
	var passwordHash []byte
	err := s.db.QueryRow(ctx, "SELECT username, project, display_name, role, password_hash FROM agentcoord_users WHERE username=$1 AND enabled", username).
		Scan(&principal.Username, &principal.Project, &principal.DisplayName, &principal.Role, &passwordHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return LoginResult{}, ErrUnauthorized
	}
	if err != nil {
		return LoginResult{}, err
	}
	if bcrypt.CompareHashAndPassword(passwordHash, []byte(password)) != nil {
		return LoginResult{}, ErrUnauthorized
	}
	token, err := secret()
	if err != nil {
		return LoginResult{}, err
	}
	digest := sha256.Sum256([]byte(token))
	expires := s.now().UTC().Add(tokenLifetime)
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return LoginResult{}, err
	}
	defer tx.Rollback(ctx)
	// Serialize token issuance with revocation for this account.
	var enabled bool
	if err := tx.QueryRow(ctx, "SELECT enabled FROM agentcoord_users WHERE username=$1 FOR UPDATE", username).Scan(&enabled); err != nil {
		return LoginResult{}, err
	}
	if !enabled {
		return LoginResult{}, ErrUnauthorized
	}
	if _, err := tx.Exec(ctx, "DELETE FROM agentcoord_tokens WHERE username=$1 AND expires_at <= now()", username); err != nil {
		return LoginResult{}, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO agentcoord_tokens (token_hash, username, expires_at) VALUES ($1,$2,$3)", digest[:], username, expires); err != nil {
		return LoginResult{}, err
	}
	return LoginResult{principal, token, expires}, tx.Commit(ctx)
}

func (s *Store) Authenticate(ctx context.Context, token string) (Principal, error) {
	if len(token) != base64.RawURLEncoding.EncodedLen(32) {
		return Principal{}, ErrUnauthorized
	}
	digest := sha256.Sum256([]byte(token))
	var principal Principal
	err := s.db.QueryRow(ctx, `SELECT u.username, u.project, u.display_name, u.role, '', '', ARRAY[]::text[]
		FROM agentcoord_tokens t JOIN agentcoord_users u USING (username)
		WHERE t.token_hash=$1 AND u.enabled AND t.expires_at > now()
		UNION ALL
		SELECT u.username, u.project, u.display_name, u.role, a.id, a.label, a.project_tags
		FROM agentcoord_agents a JOIN agentcoord_users u USING (username)
		WHERE a.token_hash=$1 AND u.enabled AND a.expires_at > now()`, digest[:]).
		Scan(&principal.Username, &principal.Project, &principal.DisplayName, &principal.Role, &principal.AgentID, &principal.AgentLabel, &principal.ProjectTags)
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, ErrUnauthorized
	}
	return principal, err
}

type queryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func checkAgent(ctx context.Context, db queryRower, project, address string) error {
	username, id, specific := strings.Cut(address, "/")
	if !slugPattern.MatchString(username) || (specific && !slugPattern.MatchString(id)) {
		return InputError("invalid agent address")
	}
	var exists bool
	err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM agentcoord_users u WHERE u.project=$1 AND u.username=$2 AND u.enabled AND u.role='agent'
		AND ($3='' OR EXISTS (
			SELECT 1 FROM agentcoord_agents a WHERE a.username=u.username AND a.id=$3 AND a.expires_at>now()
		)))`, project, username, id).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return InputError("recipient is not active in this project")
	}
	return nil
}

func secret() (string, error) {
	raw := make([]byte, 32)
	_, err := rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw), err
}

func (s *Store) read(ctx context.Context, project string) (projectState, error) {
	var raw []byte
	if err := s.db.QueryRow(ctx, "SELECT state FROM agentcoord_projects WHERE slug=$1", project).Scan(&raw); err != nil {
		return projectState{}, err
	}
	return decodeState(raw)
}

func change[T any](ctx context.Context, s *Store, who Principal, fn func(*projectState, time.Time) (T, error)) (T, error) {
	return changeTx(ctx, s, who, func(_ pgx.Tx, state *projectState, now time.Time) (T, error) {
		return fn(state, now)
	})
}

func changeTx[T any](ctx context.Context, s *Store, who Principal, fn func(pgx.Tx, *projectState, time.Time) (T, error)) (T, error) {
	project := who.Project
	var zero T
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback(ctx)
	var raw []byte
	if err := tx.QueryRow(ctx, "SELECT state FROM agentcoord_projects WHERE slug=$1 FOR UPDATE", project).Scan(&raw); err != nil {
		return zero, err
	}
	if who.AgentID != "" {
		var id string
		err := tx.QueryRow(ctx, "SELECT id FROM agentcoord_agents WHERE id=$1 AND username=$2 AND expires_at>now() FOR SHARE",
			who.AgentID, who.Username).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return zero, ErrUnauthorized
		}
		if err != nil {
			return zero, err
		}
	}
	state, err := decodeState(raw)
	if err != nil {
		return zero, err
	}
	cursor := state.Cursor
	result, err := fn(tx, &state, s.now().UTC())
	if err != nil {
		return zero, err
	}
	if state.dirty || cursor != state.Cursor {
		raw, err = json.Marshal(state)
		if err != nil {
			return zero, err
		}
		if _, err := tx.Exec(ctx, "UPDATE agentcoord_projects SET state=$2::jsonb WHERE slug=$1", project, raw); err != nil {
			return zero, err
		}
	}
	return result, tx.Commit(ctx)
}

func mustText(value, field string, max int) error {
	if strings.TrimSpace(value) == "" || len(value) > max || strings.ContainsRune(value, 0) {
		return InputError(fmt.Sprintf("%s is required and must be at most %d bytes", field, max))
	}
	return nil
}
