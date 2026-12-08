// Package orm is a read-only ORM over an Odoo database, driven by the schema
// exported by the go_orm addon.
package orm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Schema is one generation of the schema exported by the addon. Models are
// loaded lazily from go_orm_schema_model the first time they are used.
type Schema struct {
	ID               int64
	RegistrySequence int64
	ModelCount       int

	mu     sync.RWMutex
	models map[string]*Model
	loader func(name string) (*Model, error)
}

// Loaded returns how many models are in memory.
func (s *Schema) Loaded() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.models)
}

type Model struct {
	Name             string            `json:"name"`
	Table            string            `json:"table"`
	Auto             bool              `json:"auto"`
	Inherits         map[string]string `json:"inherits"`
	RecName          string            `json:"rec_name"`
	ActiveName       string            `json:"active_name"`
	ParentName       string            `json:"parent_name"`
	ParentStore      bool              `json:"parent_store"`
	Order            string            `json:"order"`
	Transient        bool              `json:"transient"`
	CheckCompanyAuto bool              `json:"check_company_auto"`
	CustomSearch     bool              `json:"custom_search"`
	Fields           map[string]*Field `json:"fields"`
}

type Field struct {
	Name             string   `json:"name"`
	Type             string   `json:"type"`
	Store            bool     `json:"store"`
	ColumnType       string   `json:"column_type"`
	Required         bool     `json:"required"`
	Readonly         bool     `json:"readonly"`
	Translate        bool     `json:"translate"`
	CompanyDependent bool     `json:"company_dependent"`
	Related          string   `json:"related"`
	Inherited        bool     `json:"inherited"`
	Compute          bool     `json:"compute"`
	Depends          []string `json:"depends"`
	Default          any      `json:"default"`
	Relation         string   `json:"relation"`
	InverseName      string   `json:"inverse_name"`
	RelationTable    string   `json:"relation_table"`
	Column1          string   `json:"column1"`
	Column2          string   `json:"column2"`
	Selection        [][]any  `json:"selection"`
	// BypassSearchAccess: 'any' on this field does not apply the comodel access
	BypassSearchAccess bool `json:"bypass_search_access"`
}

// HasColumn tells whether the field is backed by a column of the model table.
func (f *Field) HasColumn() bool {
	return f.Store && f.ColumnType != "" && f.Type != "one2many" && f.Type != "many2many"
}

func (f *Field) IsRelational() bool {
	return f.Type == "many2one" || f.Type == "one2many" || f.Type == "many2many"
}

func (f *Field) IsX2Many() bool {
	return f.Type == "one2many" || f.Type == "many2many"
}

// ParseSchema reads a whole schema from JSON: {"models": {"res.partner": {...}}}.
// Used by tests and for a schema file; the service reads the database.
func ParseSchema(data []byte) (*Schema, error) {
	var raw struct {
		Models map[string]*Model `json:"models"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse schema: %w", err)
	}
	for name, m := range raw.Models {
		if m.Fields == nil {
			return nil, fmt.Errorf("model %s has no fields", name)
		}
	}
	return &Schema{models: raw.Models, ModelCount: len(raw.Models)}, nil
}

func LoadSchemaFile(path string) (*Schema, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseSchema(data)
}

// Querier is satisfied by *pgxpool.Pool, *pgx.Conn and pgx.Tx.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// LoadSchemaDB opens the last schema generation exported by the addon. No model
// is read until it is used.
func LoadSchemaDB(ctx context.Context, q Querier) (*Schema, error) {
	s := &Schema{models: map[string]*Model{}}
	err := q.QueryRow(ctx, `SELECT id, COALESCE(registry_sequence, 0), COALESCE(model_count, 0)
		FROM go_orm_schema ORDER BY id DESC LIMIT 1`).Scan(&s.ID, &s.RegistrySequence, &s.ModelCount)
	if err != nil {
		return nil, fmt.Errorf("load schema from go_orm_schema: %w", err)
	}
	s.loader = func(name string) (*Model, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var data []byte
		err := q.QueryRow(ctx, `SELECT data::text FROM go_orm_schema_model WHERE schema_id = $1 AND model = $2`,
			s.ID, name).Scan(&data)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("unknown model %q", name)
		}
		if err != nil {
			return nil, fmt.Errorf("load model %s: %w", name, err)
		}
		var m Model
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, fmt.Errorf("parse model %s: %w", name, err)
		}
		return &m, nil
	}
	return s, nil
}

// LatestSchemaID returns the id of the newest schema generation.
func LatestSchemaID(ctx context.Context, q Querier) (int64, error) {
	var id *int64
	if err := q.QueryRow(ctx, `SELECT max(id) FROM go_orm_schema`).Scan(&id); err != nil {
		return 0, err
	}
	if id == nil {
		return 0, nil
	}
	return *id, nil
}

// RegistrySequence returns Odoo's registry signaling value (Odoo 20: orm_signaling_registry).
func RegistrySequence(ctx context.Context, q Querier) (int64, error) {
	var seq *int64
	if err := q.QueryRow(ctx, `SELECT max(id) FROM orm_signaling_registry`).Scan(&seq); err != nil {
		return 0, err
	}
	if seq == nil {
		return 0, nil
	}
	return *seq, nil
}

func (s *Schema) Model(name string) (*Model, error) {
	s.mu.RLock()
	m, ok := s.models[name]
	s.mu.RUnlock()
	if ok {
		return m, nil
	}
	if s.loader == nil {
		return nil, fmt.Errorf("unknown model %q", name)
	}
	m, err := s.loader(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if prev, ok := s.models[name]; ok {
		m = prev // another goroutine loaded it first
	} else {
		s.models[name] = m
	}
	s.mu.Unlock()
	return m, nil
}

func (m *Model) Field(name string) (*Field, error) {
	if name == "id" {
		return idField, nil
	}
	f, ok := m.Fields[name]
	if !ok {
		return nil, fmt.Errorf("unknown field %s.%s", m.Name, name)
	}
	return f, nil
}

var idField = &Field{Name: "id", Type: "integer", Store: true, ColumnType: "int4", Required: true}
