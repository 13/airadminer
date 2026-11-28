package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

type FKRef struct {
	Name   string `json:"name"`
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Column string `json:"column"`
}

type Incoming struct {
	Name      string `json:"name"`
	Schema    string `json:"schema"`
	Table     string `json:"table"`
	Column    string `json:"column"`    // column on the referencing table
	RefColumn string `json:"refColumn"` // column on this table
}

type Column struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"` // formatted, e.g. "character varying(80)"
	Udt       string   `json:"udt"`  // base type name, e.g. "varchar", "_int4"
	Cat       string   `json:"cat"`  // pg_type.typcategory of the base type
	Nullable  bool     `json:"nullable"`
	Default   *string  `json:"default"`
	Identity  string   `json:"identity,omitempty"`  // "a" always, "d" by default
	Generated string   `json:"generated,omitempty"` // "s" stored
	Comment   *string  `json:"comment"`
	Enum      []string `json:"enum,omitempty"`
	FK        *FKRef   `json:"fk,omitempty"`
	// PK marks a column of the row key: the primary key or, without one,
	// the unique index named by TableMeta.KeyIndex.
	PK bool `json:"pk"`
}

type Index struct {
	Name    string `json:"name"`
	Def     string `json:"def"`
	Primary bool   `json:"primary"`
	Unique  bool   `json:"unique"`
	Size    int64  `json:"size"`
}

type Constraint struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Def  string `json:"def"`
}

type TableMeta struct {
	Schema   string   `json:"schema"`
	Name     string   `json:"name"`
	Kind     string   `json:"kind"`
	OID      uint32   `json:"oid"`
	Estimate int64    `json:"estimate"`
	Size     *int64   `json:"size"`
	Comment  *string  `json:"comment"`
	Columns  []Column `json:"columns"`
	PK       []string `json:"pk"`
	KeyMode  string   `json:"keyMode"` // "pk", "ctid" or "" (read-only)
	// KeyIndex names the unique index that serves as the row key when the
	// table has no primary key; PK then lists its columns.
	KeyIndex string `json:"keyIndex,omitempty"`
	// Inherited is set when other tables inherit from this one, such as
	// the chunks of a TimescaleDB hypertable. A scan of the parent then
	// returns their rows too, and ctid (and even ctid with xmin) can repeat
	// across them, so ctid keys also carry the tableoid.
	Inherited  bool `json:"-"`
	Hypertable bool `json:"hypertable,omitempty"`
	// Dimensions are the partitioning columns of a hypertable. A row whose
	// value in one of them changes may belong in another chunk, which
	// TimescaleDB does not move it to, so such updates delete and insert.
	Dimensions  []string     `json:"dimensions,omitempty"`
	Indexes     []Index      `json:"indexes"`
	Constraints []Constraint `json:"constraints"`
	Incoming    []Incoming   `json:"incoming"`
	ViewDef     *string      `json:"viewDef,omitempty"`
}

func (m *TableMeta) column(name string) *Column {
	for i := range m.Columns {
		if m.Columns[i].Name == name {
			return &m.Columns[i]
		}
	}
	return nil
}

type TableInfo struct {
	Schema   string  `json:"schema"`
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	Estimate int64   `json:"estimate"`
	Size     *int64  `json:"size"`
	Comment  *string `json:"comment"`
	// Hypertable marks a TimescaleDB hypertable.
	Hypertable bool `json:"hypertable,omitempty"`
}

// userSchemas leaves out the system schemas, and TimescaleDB's: its
// internal schemas hold one table per chunk, thousands in a large database.
const userSchemas = `n.nspname NOT IN ('pg_catalog','information_schema','timescaledb_information','timescaledb_experimental') AND n.nspname NOT LIKE 'pg\_toast%' AND n.nspname NOT LIKE 'pg\_temp\_%' AND n.nspname NOT LIKE '\_timescaledb\_%'`

// rowEstimate is the SQL for the row estimate of the relation c: the
// planner's figure when the table was analyzed, else the live tuple
// counter, which counts inserts before the first analyze (autovacuum skips
// tables with fewer than about 50 changed rows). The counter is 0 after a
// statistics reset too, so 0 from it reads as unknown, -1. A partitioned
// table is never analyzed by autovacuum, so it sums its leaf partitions.
const rowEstimate = `CASE
	WHEN c.relkind = 'p' THEN (
	  SELECT CASE WHEN count(*) = 0 OR bool_or(e >= 0) THEN COALESCE(sum(greatest(e, 0)), 0)::bigint ELSE -1 END
	  FROM pg_partition_tree(c.oid) t
	  JOIN pg_class l ON l.oid = t.relid
	  CROSS JOIN LATERAL (SELECT CASE WHEN l.reltuples >= 0 THEN l.reltuples::bigint
	                                  WHEN pg_stat_get_live_tuples(l.oid) > 0 THEN pg_stat_get_live_tuples(l.oid)
	                                  ELSE -1 END AS e) x
	  WHERE t.isleaf)
	WHEN c.reltuples >= 0 THEN c.reltuples::bigint
	WHEN pg_stat_get_live_tuples(c.oid) > 0 THEN pg_stat_get_live_tuples(c.oid)
	ELSE -1 END`

// hyperInfo describes a TimescaleDB hypertable. Its rows live in chunk
// tables (and compressed chunks in tables of their own), so pg_class has
// the figures of an empty table for the hypertable itself. A continuous
// aggregate is a view whose rows live in a hypertable of its own; view
// marks it, with the figures of that hypertable.
type hyperInfo struct {
	size, rows int64
	compressed bool
	view       bool
}

// hypertables returns the hypertables and continuous aggregates of the
// database by oid, or only the given one when oid is not 0. It returns nil
// without TimescaleDB, and also when the lookup fails: the figures are a
// nicety, not a requirement.
func hypertables(ctx context.Context, q querier, oid uint32) map[uint32]hyperInfo {
	var has bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&has); err != nil || !has {
		return nil
	}
	out := map[uint32]hyperInfo{}
	src := map[uint32]uint32{} // the hypertable holding the rows, by the oid it is listed under
	scan := func(sql string) bool {
		rows, err := q.Query(ctx, sql, oid)
		if err != nil {
			return false
		}
		defer rows.Close()
		for rows.Next() {
			var o, ht uint32
			var size, n *int64
			var h hyperInfo
			if rows.Scan(&o, &ht, &size, &n, &h.compressed, &h.view) != nil {
				return false
			}
			if size != nil {
				h.size = *size
			}
			if n != nil {
				h.rows = *n
			}
			out[o], src[ht] = h, o
		}
		return rows.Err() == nil
	}
	if !scan(`
		SELECT c.oid, c.oid, hypertable_size(c.oid), approximate_row_count(c.oid), h.compression_enabled, false
		FROM timescaledb_information.hypertables h
		JOIN pg_namespace n ON n.nspname = h.hypertable_schema
		JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = h.hypertable_name
		WHERE $1::oid = 0 OR c.oid = $1::oid`) {
		return nil
	}
	// Continuous aggregates are looked up apart, so that a failure here
	// still leaves the hypertables.
	scan(`
		SELECT v.oid, m.oid, hypertable_size(m.oid), approximate_row_count(m.oid), false, true
		FROM timescaledb_information.continuous_aggregates a
		JOIN pg_class v ON v.oid = to_regclass(quote_ident(a.view_schema) || '.' || quote_ident(a.view_name))
		JOIN pg_class m ON m.oid = to_regclass(quote_ident(a.materialization_hypertable_schema) || '.' || quote_ident(a.materialization_hypertable_name))
		WHERE $1::oid = 0 OR v.oid = $1::oid`)
	if len(src) == 0 {
		return out
	}
	hts := make([]uint32, 0, len(src))
	for ht := range src {
		hts = append(hts, ht)
	}
	// approximate_row_count reads reltuples, which says 0 for a compressed
	// chunk (its rows live in a compressed table that autovacuum may never
	// analyze) and -1 for a chunk not analyzed yet. Count those from the
	// row count recorded at compression and from the live tuple counter
	// instead, and keep whichever figure is larger. The catalog is
	// internal and its layout changes between versions (a chunk row names
	// its table by relid since 2.2x, by schema_name and table_name
	// before), so the chunk row is read as JSON, and a failed lookup
	// leaves the first figures alone.
	rows, err := q.Query(ctx, `
		SELECT i.inhparent, sum(COALESCE(z.n, 0) +
		         CASE WHEN cc.reltuples >= 0 THEN cc.reltuples::bigint
		              ELSE COALESCE(pg_stat_get_live_tuples(cc.oid), 0) END)::bigint
		FROM pg_inherits i
		JOIN pg_class cc ON cc.oid = i.inhrelid
		LEFT JOIN (
		  SELECT CASE WHEN j ? 'relid' THEN to_regclass(j->>'relid')
		              ELSE to_regclass(quote_ident(j->>'schema_name') || '.' || quote_ident(j->>'table_name')) END AS rel,
		         s.numrows_pre_compression AS n
		  FROM _timescaledb_catalog.hypertable h
		  JOIN _timescaledb_catalog.chunk ch ON ch.hypertable_id = h.id
		  CROSS JOIN LATERAL to_jsonb(ch) j
		  JOIN _timescaledb_catalog.compression_chunk_size s ON s.chunk_id = ch.id
		  WHERE to_regclass(quote_ident(h.schema_name) || '.' || quote_ident(h.table_name)) = ANY($1::oid[])
		) z ON z.rel = cc.oid
		WHERE i.inhparent = ANY($1::oid[])
		GROUP BY i.inhparent`, hts)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var ht uint32
		var n int64
		if rows.Scan(&ht, &n) != nil {
			return out
		}
		o := src[ht]
		if h, ok := out[o]; ok && n > h.rows {
			h.rows = n
			out[o] = h
		}
	}
	return out
}

func listTables(ctx context.Context, q querier) ([]TableInfo, []string, error) {
	rows, err := q.Query(ctx, `
		SELECT c.oid, n.nspname, c.relname, c.relkind::text, `+rowEstimate+`,
		       CASE WHEN c.relkind IN ('r','m','p') THEN pg_total_relation_size(c.oid) END,
		       obj_description(c.oid, 'pg_class')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r','v','m','f','p') AND NOT c.relispartition AND `+userSchemas+`
		ORDER BY 2, 3`)
	if err != nil {
		return nil, nil, err
	}
	var oids []uint32
	tables, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TableInfo, error) {
		var t TableInfo
		var oid uint32
		err := r.Scan(&oid, &t.Schema, &t.Name, &t.Kind, &t.Estimate, &t.Size, &t.Comment)
		oids = append(oids, oid)
		return t, err
	})
	if err != nil {
		return nil, nil, err
	}
	if hts := hypertables(ctx, q, 0); hts != nil {
		for i, oid := range oids {
			if h, ok := hts[oid]; ok {
				size := h.size
				tables[i].Size, tables[i].Estimate, tables[i].Hypertable = &size, h.rows, !h.view
			}
		}
	}
	rows, err = q.Query(ctx, `SELECT n.nspname FROM pg_namespace n WHERE `+userSchemas+` ORDER BY n.nspname = 'public' DESC, 1`)
	if err != nil {
		return nil, nil, err
	}
	schemas, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return tables, schemas, err
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (db *DB) tableMeta(ctx context.Context, schema, name string, fresh bool) (*TableMeta, error) {
	key := schema + "\x00" + name
	if !fresh {
		db.metaMu.Lock()
		m := db.metaCache[key]
		db.metaMu.Unlock()
		if m != nil {
			return m, nil
		}
	}
	m, err := loadMeta(ctx, db.pool, schema, name)
	if err != nil {
		return nil, err
	}
	db.metaMu.Lock()
	db.metaCache[key] = m
	db.metaMu.Unlock()
	return m, nil
}

func loadMeta(ctx context.Context, q querier, schema, name string) (*TableMeta, error) {
	m := &TableMeta{Schema: schema, Name: name}
	err := q.QueryRow(ctx, `
		SELECT c.oid, c.relkind::text, `+rowEstimate+`,
		       CASE WHEN c.relkind IN ('r','m','p') THEN pg_total_relation_size(c.oid) END,
		       obj_description(c.oid, 'pg_class'),
		       CASE WHEN c.relkind IN ('v','m') THEN pg_get_viewdef(c.oid, true) END,
		       c.relhassubclass
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relname = $2`, schema, name).
		Scan(&m.OID, &m.Kind, &m.Estimate, &m.Size, &m.Comment, &m.ViewDef, &m.Inherited)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("table %s.%s does not exist", schema, name)
	}
	if err != nil {
		return nil, err
	}

	rows, err := q.Query(ctx, `
		SELECT a.attname, format_type(a.atttypid, a.atttypmod),
		       COALESCE(bt.typname, t.typname)::text, COALESCE(bt.typcategory, t.typcategory)::text,
		       NOT a.attnotnull, pg_get_expr(d.adbin, d.adrelid),
		       a.attidentity::text, a.attgenerated::text, col_description(a.attrelid, a.attnum),
		       CASE WHEN COALESCE(bt.typtype, t.typtype) = 'e' THEN
		         (SELECT array_agg(e.enumlabel::text ORDER BY e.enumsortorder) FROM pg_enum e WHERE e.enumtypid = COALESCE(bt.oid, t.oid))
		       END
		FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		LEFT JOIN pg_type bt ON t.typtype = 'd' AND bt.oid = t.typbasetype
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE a.attrelid = $1 AND a.attnum > 0 AND NOT a.attisdropped
		ORDER BY a.attnum`, m.OID)
	if err != nil {
		return nil, err
	}
	m.Columns, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Column, error) {
		var c Column
		err := r.Scan(&c.Name, &c.Type, &c.Udt, &c.Cat, &c.Nullable, &c.Default, &c.Identity, &c.Generated, &c.Comment, &c.Enum)
		return c, err
	})
	if err != nil {
		return nil, err
	}

	rows, err = q.Query(ctx, `
		SELECT a.attname FROM pg_index i
		JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = $1 AND i.indisprimary
		ORDER BY array_position(i.indkey::int2[], a.attnum)`, m.OID)
	if err != nil {
		return nil, err
	}
	if m.PK, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, err
	}
	compressed := false
	if m.Kind == "r" && m.Inherited {
		if h, ok := hypertables(ctx, q, m.OID)[m.OID]; ok {
			size := h.size
			m.Size, m.Estimate, m.Hypertable, compressed = &size, h.rows, true, h.compressed
			rows, err := q.Query(ctx, `SELECT column_name::text FROM timescaledb_information.dimensions
				WHERE hypertable_schema = $1 AND hypertable_name = $2 ORDER BY dimension_number`, m.Schema, m.Name)
			if err != nil {
				return nil, err
			}
			if m.Dimensions, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return nil, err
			}
		}
	}
	if m.Kind == "v" {
		if h, ok := hypertables(ctx, q, m.OID)[m.OID]; ok && h.view {
			size := h.size
			m.Size, m.Estimate = &size, h.rows
		}
	}
	// Without a primary key, a unique index on not-null columns names each
	// row just as well. It must be plain (no expressions, no predicate),
	// valid and checked at once. A unique index on a plain inheritance
	// parent does not cover its children, so only hypertables (whose
	// unique indexes hold the time column and span all chunks) and
	// partitioned tables qualify among tables with children.
	if len(m.PK) == 0 && (m.Kind == "p" || (m.Kind == "r" && (!m.Inherited || m.Hypertable))) {
		if m.KeyIndex, m.PK, err = uniqueKey(ctx, q, m.OID); err != nil {
			return nil, err
		}
	}
	for _, p := range m.PK {
		if c := m.column(p); c != nil {
			c.PK = true
		}
	}
	switch {
	case len(m.PK) > 0 && (m.Kind == "r" || m.Kind == "p"):
		m.KeyMode = "pk"
	case m.Kind == "r" && !compressed:
		// A hypertable with compression cannot be read with ctid or xmin
		// ("transparent decompression only supports tableoid system
		// column"), so without a primary key it stays read-only.
		m.KeyMode = "ctid"
	}

	// Single-column foreign keys become per-column links.
	rows, err = q.Query(ctx, `
		SELECT con.conname, cardinality(con.conkey),
		       (SELECT attname FROM pg_attribute WHERE attrelid = con.conrelid AND attnum = con.conkey[1]),
		       fn.nspname, fc.relname,
		       (SELECT attname FROM pg_attribute WHERE attrelid = con.confrelid AND attnum = con.confkey[1])
		FROM pg_constraint con
		JOIN pg_class fc ON fc.oid = con.confrelid
		JOIN pg_namespace fn ON fn.oid = fc.relnamespace
		WHERE con.conrelid = $1 AND con.contype = 'f'`, m.OID)
	if err != nil {
		return nil, err
	}
	type fkRow struct {
		fk   FKRef
		n    int
		attr string
	}
	fks, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (fkRow, error) {
		var f fkRow
		err := r.Scan(&f.fk.Name, &f.n, &f.attr, &f.fk.Schema, &f.fk.Table, &f.fk.Column)
		return f, err
	})
	if err != nil {
		return nil, err
	}
	for _, f := range fks {
		if f.n != 1 {
			continue
		}
		if c := m.column(f.attr); c != nil && c.FK == nil {
			fk := f.fk
			c.FK = &fk
		}
	}

	rows, err = q.Query(ctx, `
		SELECT con.conname, n.nspname, c.relname,
		       (SELECT attname FROM pg_attribute WHERE attrelid = con.conrelid AND attnum = con.conkey[1]),
		       (SELECT attname FROM pg_attribute WHERE attrelid = con.confrelid AND attnum = con.confkey[1])
		FROM pg_constraint con
		JOIN pg_class c ON c.oid = con.conrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE con.confrelid = $1 AND con.contype = 'f' AND cardinality(con.conkey) = 1 AND NOT c.relispartition
		ORDER BY 2, 3, 4`, m.OID)
	if err != nil {
		return nil, err
	}
	m.Incoming, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Incoming, error) {
		var in Incoming
		err := r.Scan(&in.Name, &in.Schema, &in.Table, &in.Column, &in.RefColumn)
		return in, err
	})
	if err != nil {
		return nil, err
	}

	rows, err = q.Query(ctx, `
		SELECT ic.relname, pg_get_indexdef(i.indexrelid), i.indisprimary, i.indisunique, pg_relation_size(i.indexrelid)
		FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid
		WHERE i.indrelid = $1 ORDER BY i.indisprimary DESC, ic.relname`, m.OID)
	if err != nil {
		return nil, err
	}
	m.Indexes, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Index, error) {
		var ix Index
		err := r.Scan(&ix.Name, &ix.Def, &ix.Primary, &ix.Unique, &ix.Size)
		return ix, err
	})
	if err != nil {
		return nil, err
	}

	rows, err = q.Query(ctx, `
		SELECT conname, CASE contype WHEN 'p' THEN 'primary key' WHEN 'f' THEN 'foreign key' WHEN 'u' THEN 'unique'
		                             WHEN 'c' THEN 'check' WHEN 'x' THEN 'exclusion' WHEN 'n' THEN 'not null' ELSE contype::text END,
		       pg_get_constraintdef(oid, true)
		FROM pg_constraint WHERE conrelid = $1 AND contype <> 'n'
		ORDER BY array_position(ARRAY['p','u','f','c','x']::"char"[], contype), conname`, m.OID)
	if err != nil {
		return nil, err
	}
	m.Constraints, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (Constraint, error) {
		var c Constraint
		err := r.Scan(&c.Name, &c.Type, &c.Def)
		return c, err
	})
	if err != nil {
		return nil, err
	}
	if m.Columns == nil {
		m.Columns = []Column{}
	}
	return m, nil
}

// uniqueKey returns the unique index that can stand in for a missing
// primary key, and its key columns in order: the one with the fewest
// columns, then by name. It returns "" when there is none.
func uniqueKey(ctx context.Context, q querier, oid uint32) (string, []string, error) {
	var name string
	var cols []string
	err := q.QueryRow(ctx, `
		SELECT ic.relname,
		       ARRAY(SELECT a.attname FROM unnest(i.indkey::int2[]) WITH ORDINALITY k(n, o)
		             JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.n
		             WHERE k.o <= i.indnkeyatts ORDER BY k.o)
		FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid
		WHERE i.indrelid = $1 AND i.indisunique AND i.indisvalid AND i.indimmediate
		  AND i.indpred IS NULL AND i.indexprs IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM unnest(i.indkey::int2[]) WITH ORDINALITY k(n, o)
		      LEFT JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = k.n
		      WHERE k.o <= i.indnkeyatts AND (k.n = 0 OR NOT a.attnotnull))
		ORDER BY i.indnkeyatts, ic.relname LIMIT 1`, oid).Scan(&name, &cols)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, nil
	}
	return name, cols, err
}
