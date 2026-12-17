// Package doctor checks a database + local environment for Kaptanto readiness.
package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type Status string

const (
	StatusPass Status = "pass"
	StatusWarn Status = "warn"
	StatusFail Status = "fail"
)

type Item struct {
	Name    string `json:"name"`
	Status  Status `json:"status"`
	Message string `json:"message"`
	FixSQL  string `json:"fix_sql,omitempty"`
}

type Result struct {
	SourceType string `json:"source_type"`
	OK         bool   `json:"ok"`
	Items      []Item `json:"items"`
}

func (r *Result) add(i Item) { r.Items = append(r.Items, i) }

// Run executes readiness probes for a Postgres or MongoDB source.
func Run(ctx context.Context, source string, tables []string) *Result {
	res := &Result{SourceType: "postgres"}
	if strings.HasPrefix(source, "mongodb://") || strings.HasPrefix(source, "mongodb+srv://") {
		res.SourceType = "mongodb"
		runMongo(ctx, source, res)
	} else {
		runPostgres(ctx, source, tables, res)
	}
	res.OK = true
	for _, it := range res.Items {
		if it.Status == StatusFail {
			res.OK = false
			break
		}
	}
	return res
}

//nolint:gocyclo // independent catalog probes and permission checks
func runPostgres(ctx context.Context, source string, tables []string, res *Result) {
	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	conn, err := pgx.Connect(pctx, source)
	if err != nil {
		res.add(Item{Name: "connect", Status: StatusFail, Message: "cannot connect to Postgres: " + err.Error()})
		return
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if err := conn.Ping(pctx); err != nil {
		res.add(Item{Name: "connect", Status: StatusFail, Message: "ping failed: " + err.Error()})
		return
	}
	res.add(Item{Name: "connect", Status: StatusPass, Message: "connected"})

	var walLevel string
	if err := conn.QueryRow(pctx, "SHOW wal_level").Scan(&walLevel); err != nil {
		res.add(Item{Name: "wal_level", Status: StatusFail, Message: err.Error()})
	} else if walLevel == "logical" {
		res.add(Item{Name: "wal_level", Status: StatusPass, Message: "wal_level = logical"})
	} else {
		res.add(Item{Name: "wal_level", Status: StatusFail, Message: fmt.Sprintf("wal_level is %q, must be logical", walLevel), FixSQL: "ALTER SYSTEM SET wal_level = 'logical';\n-- restart Postgres, then verify with: SHOW wal_level;"})
	}

	for _, setting := range []string{"max_replication_slots", "max_wal_senders"} {
		var raw string
		if err := conn.QueryRow(pctx, "SHOW "+setting).Scan(&raw); err != nil {
			res.add(Item{Name: setting, Status: StatusWarn, Message: err.Error()})
			continue
		}
		if strings.TrimSpace(raw) == "0" {
			res.add(Item{Name: setting, Status: StatusFail, Message: setting + " is 0", FixSQL: fmt.Sprintf("ALTER SYSTEM SET %s = 10;\n-- restart Postgres", setting)})
		} else {
			res.add(Item{Name: setting, Status: StatusPass, Message: setting + " = " + raw})
		}
	}

	var rolRepl, rolSuper bool
	if err := conn.QueryRow(pctx, "SELECT rolreplication, rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&rolRepl, &rolSuper); err != nil {
		res.add(Item{Name: "replication_privilege", Status: StatusWarn, Message: err.Error()})
	} else if rolRepl || rolSuper {
		res.add(Item{Name: "replication_privilege", Status: StatusPass, Message: "role has replication privilege"})
	} else {
		res.add(Item{Name: "replication_privilege", Status: StatusFail, Message: "current role lacks REPLICATION", FixSQL: "ALTER ROLE <user> WITH REPLICATION;"})
	}

	// Discover tables if none specified.
	if len(tables) == 0 {
		rows, err := conn.Query(pctx, `SELECT schemaname || '.' || tablename FROM pg_tables WHERE schemaname NOT IN ('pg_catalog','information_schema') ORDER BY 1 LIMIT 200`)
		if err == nil {
			for rows.Next() {
				var t string
				if rows.Scan(&t) == nil {
					tables = append(tables, t)
				}
			}
			rows.Close()
		}
	}

	var noSelect, noPK, defaultRI []string
	for _, t := range tables {
		var hasSelect bool
		if err := conn.QueryRow(pctx, `SELECT has_table_privilege(current_user, $1, 'SELECT')`, t).Scan(&hasSelect); err == nil && !hasSelect {
			noSelect = append(noSelect, t)
		}
		var pkCount int
		if err := conn.QueryRow(pctx, `
SELECT count(*)
FROM pg_index i
WHERE i.indrelid = $1::regclass AND i.indisprimary`, t).Scan(&pkCount); err == nil && pkCount == 0 {
			noPK = append(noPK, t)
		}
		var relReplIdent string
		if err := conn.QueryRow(pctx, `SELECT c.relreplident::text FROM pg_class c WHERE c.oid = $1::regclass`, t).Scan(&relReplIdent); err == nil && relReplIdent != "f" {
			defaultRI = append(defaultRI, t)
		}
	}
	if len(tables) == 0 {
		res.add(Item{Name: "tables", Status: StatusWarn, Message: "no user tables found to check"})
	} else {
		res.add(Item{Name: "tables", Status: StatusPass, Message: fmt.Sprintf("checked %d table(s)", len(tables))})
	}
	if len(noSelect) > 0 {
		res.add(Item{Name: "select_privilege", Status: StatusFail, Message: "no SELECT privilege on: " + strings.Join(noSelect, ", "), FixSQL: "GRANT SELECT ON TABLE " + strings.Join(noSelect, ", ") + " TO <user>;"})
	} else if len(tables) > 0 {
		res.add(Item{Name: "select_privilege", Status: StatusPass, Message: "SELECT granted on checked tables"})
	}
	if len(noPK) > 0 {
		res.add(Item{Name: "primary_key", Status: StatusWarn, Message: "tables without primary key cannot be replicated safely: " + strings.Join(noPK, ", ")})
	}
	if len(defaultRI) > 0 {
		var fixes []string
		for _, t := range defaultRI {
			fixes = append(fixes, "ALTER TABLE "+t+" REPLICA IDENTITY FULL;")
		}
		res.add(Item{Name: "replica_identity", Status: StatusWarn, Message: "tables without REPLICA IDENTITY FULL (deletes capture only the primary key): " + strings.Join(defaultRI, ", "), FixSQL: strings.Join(fixes, "\n")})
	} else if len(tables) > 0 {
		res.add(Item{Name: "replica_identity", Status: StatusPass, Message: "all checked tables have REPLICA IDENTITY FULL"})
	}
}

func runMongo(ctx context.Context, source string, res *Result) {
	mctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(source).SetConnectTimeout(5 * time.Second))
	if err != nil {
		res.add(Item{Name: "connect", Status: StatusFail, Message: "cannot connect to MongoDB: " + err.Error()})
		return
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	if err := client.Ping(mctx, nil); err != nil {
		res.add(Item{Name: "connect", Status: StatusFail, Message: "ping failed: " + err.Error()})
		return
	}
	res.add(Item{Name: "connect", Status: StatusPass, Message: "connected"})
	var hello bson.M
	if err := client.Database("admin").RunCommand(mctx, bson.D{{Key: "hello", Value: 1}}).Decode(&hello); err != nil {
		res.add(Item{Name: "replica_set", Status: StatusWarn, Message: "hello failed: " + err.Error()})
		return
	}
	res.add(replicaSetCheck(hello))
}

func replicaSetCheck(hello bson.M) Item {
	if setName, _ := hello["setName"].(string); setName != "" {
		return Item{Name: "replica_set", Status: StatusPass, Message: "replica set " + setName}
	}
	return Item{Name: "replica_set", Status: StatusFail, Message: "MongoDB is not running as a replica set; Change Streams require one"}
}

// Render writes a human-readable checklist.
func Render(w io.Writer, r *Result) {
	for _, it := range r.Items {
		sym := "PASS"
		switch it.Status {
		case StatusWarn:
			sym = "WARN"
		case StatusFail:
			sym = "FAIL"
		}
		_, _ = fmt.Fprintf(w, "[%s] %s: %s\n", sym, it.Name, it.Message)
		if it.FixSQL != "" {
			for _, line := range strings.Split(it.FixSQL, "\n") {
				_, _ = fmt.Fprintf(w, "       fix: %s\n", line)
			}
		}
	}
	if r.OK {
		_, _ = fmt.Fprintln(w, "ready: all checks passed (warnings may still apply)")
	} else {
		_, _ = fmt.Fprintln(w, "not ready: fix FAIL items above")
	}
}

// MarshalJSON helper for CLI --json.
func MarshalJSON(r *Result) ([]byte, error) { return json.MarshalIndent(r, "", "  ") }
