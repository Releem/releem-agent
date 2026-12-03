package querycollect

import (
	"context"
	"database/sql"
	"time"
)

// Resolve looks up, in performance_schema, the thread, current schema and
// prepared statement texts of connections that the tracer saw without their
// handshake or PREPARE (they existed before the agent started).
//
// socket_instances.SOCKET_ID is the server-side file descriptor and
// prepared_statements_instances.STATEMENT_ID is the statement id of the
// binary protocol, so both map directly to tracer events.
func Resolve(ctx context.Context, db *sql.DB, us []Unresolved) ([]Resolution, error) {
	if len(us) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	fds := make([]uint64, 0, len(us))
	for _, u := range us {
		fds = append(fds, uint64(u.FD))
	}
	threadByFD := map[uint32]uint64{}
	rows, err := db.QueryContext(ctx, "SELECT SOCKET_ID, THREAD_ID FROM performance_schema.socket_instances "+
		"WHERE EVENT_NAME = 'wait/io/socket/sql/client_connection' AND THREAD_ID IS NOT NULL AND SOCKET_ID IN ("+inList(fds)+")")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var fd uint32
		var tid uint64
		if err := rows.Scan(&fd, &tid); err != nil {
			rows.Close()
			return nil, err
		}
		threadByFD[fd] = tid
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(threadByFD) == 0 {
		return resolutionsNotFound(us), nil
	}

	tids := make([]uint64, 0, len(threadByFD))
	for _, tid := range threadByFD {
		tids = append(tids, tid)
	}
	schemaByThread := map[uint64]string{}
	rows, err = db.QueryContext(ctx, "SELECT THREAD_ID, IFNULL(PROCESSLIST_DB, '') FROM performance_schema.threads WHERE THREAD_ID IN ("+inList(tids)+")")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var tid uint64
		var schema string
		if err := rows.Scan(&tid, &schema); err != nil {
			rows.Close()
			return nil, err
		}
		schemaByThread[tid] = schema
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	texts := map[uint64]map[uint32]string{}
	needTexts := false
	for _, u := range us {
		if len(u.StmtIDs) > 0 {
			needTexts = true
			break
		}
	}
	if needTexts {
		rows, err = db.QueryContext(ctx, "SELECT OWNER_THREAD_ID, STATEMENT_ID, SQL_TEXT FROM performance_schema.prepared_statements_instances "+
			"WHERE SQL_TEXT IS NOT NULL AND OCTET_LENGTH(SQL_TEXT) < @@performance_schema_max_sql_text_length AND OWNER_THREAD_ID IN ("+inList(tids)+")")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var tid uint64
			var id uint32
			var text string
			if err := rows.Scan(&tid, &id, &text); err != nil {
				rows.Close()
				return nil, err
			}
			if texts[tid] == nil {
				texts[tid] = map[uint32]string{}
			}
			texts[tid][id] = text
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}

	out := make([]Resolution, 0, len(us))
	for _, u := range us {
		r := Resolution{Unresolved: u}
		if tid, ok := threadByFD[u.FD]; ok {
			r.Schema, r.Found = schemaByThread[tid]
			r.StmtTexts = map[uint32]string{}
			for _, id := range u.StmtIDs {
				if t, ok := texts[tid][id]; ok {
					r.StmtTexts[id] = t
				}
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func resolutionsNotFound(us []Unresolved) []Resolution {
	out := make([]Resolution, 0, len(us))
	for _, u := range us {
		out = append(out, Resolution{Unresolved: u})
	}
	return out
}
