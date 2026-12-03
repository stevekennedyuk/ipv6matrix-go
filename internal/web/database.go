package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

var errTooManyRows = errors.New("result exceeds row limit")

type Result struct {
	Columns []string
	Rows    []map[string]any
}

func OpenDatabase(env string) (*sql.DB, error) {
	raw := os.Getenv(env)
	if raw == "" {
		return nil, nil
	}
	cfg, err := mysql.ParseDSN(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid MySQL DSN in the configured environment variable")
	}
	cfg.MultiStatements = false
	cfg.ParseTime = true
	if cfg.Timeout == 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.ReadTimeout == 0 {
		cfg.ReadTimeout = 15 * time.Second
	}
	if cfg.WriteTimeout == 0 {
		cfg.WriteTimeout = 5 * time.Second
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxLifetime(5 * time.Minute)
	return db, nil
}

func executeQuery(ctx context.Context, db *sql.DB, q Query, maxRows int) (Result, error) {
	rows, err := db.QueryContext(ctx, q.SQL, q.Args...)
	if err != nil {
		return Result{}, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return Result{}, err
	}
	types, err := rows.ColumnTypes()
	if err != nil {
		return Result{}, err
	}
	result := Result{Columns: columns, Rows: []map[string]any{}}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	for rows.Next() {
		if len(result.Rows) >= maxRows {
			return Result{}, errTooManyRows
		}
		if err = rows.Scan(pointers...); err != nil {
			return Result{}, err
		}
		row := make(map[string]any, len(columns))
		for i, column := range columns {
			value, err := normaliseValue(values[i], types[i].DatabaseTypeName(), column)
			if err != nil {
				return Result{}, err
			}
			row[column] = value
		}
		result.Rows = append(result.Rows, row)
	}
	return result, rows.Err()
}
func normaliseValue(value any, kind, column string) (any, error) {
	if date, ok := value.(time.Time); ok {
		return date.Format("2006-01-02"), nil
	}
	if bytes, ok := value.([]byte); ok {
		value = string(bytes)
	}
	if raw, ok := value.(string); ok {
		if column == "date" {
			if len(raw) >= 10 {
				return raw[:10], nil
			}
			return raw, nil
		}
		kind = strings.ToUpper(kind)
		if strings.Contains(kind, "INT") || strings.Contains(kind, "DECIMAL") || kind == "NUMERIC" || kind == "REAL" || kind == "FLOAT" || kind == "DOUBLE" {
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
				return n, nil
			}
			n, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid numeric database value")
			}
			return n, nil
		}
	}
	return value, nil
}
