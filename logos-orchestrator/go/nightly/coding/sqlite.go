package coding

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>
#include <string.h>

static int authorize(void *table, int action, const char *name, const char *column,
                     const char *database, const char *origin) {
	if (action == SQLITE_SELECT)
		return SQLITE_OK;
	if (action == SQLITE_READ && !origin && name && database &&
	    strcmp(database, "main") == 0 && strcmp(name, (const char *)table) == 0)
		return SQLITE_OK;
	return SQLITE_DENY;
}

static int interrupt_query(void *unused) { return 1; }

static int restrict_query(sqlite3 *db, char *table) {
	sqlite3_limit(db, SQLITE_LIMIT_LENGTH, 4096);
	sqlite3_limit(db, SQLITE_LIMIT_SQL_LENGTH, 4096);
	sqlite3_limit(db, SQLITE_LIMIT_EXPR_DEPTH, 24);
	sqlite3_limit(db, SQLITE_LIMIT_COLUMN, 16);
	sqlite3_limit(db, SQLITE_LIMIT_COMPOUND_SELECT, 2);
	sqlite3_limit(db, SQLITE_LIMIT_VDBE_OP, 500);
	sqlite3_limit(db, SQLITE_LIMIT_VARIABLE_NUMBER, 8);
	sqlite3_progress_handler(db, 5000, interrupt_query, NULL);
	return sqlite3_set_authorizer(db, authorize, table);
}

static int open_case(sqlite3 **db, const char *setup) {
	int flags = SQLITE_OPEN_READWRITE | SQLITE_OPEN_CREATE | SQLITE_OPEN_MEMORY | SQLITE_OPEN_PRIVATECACHE;
	int rc = sqlite3_open_v2(":memory:", db, flags, NULL);
	if (rc != SQLITE_OK)
		return rc;
	return sqlite3_exec(*db, setup, NULL, NULL, NULL);
}

static int bind_text(sqlite3_stmt *stmt, int index, const char *value) {
	return sqlite3_bind_text(stmt, index, value, -1, SQLITE_TRANSIENT);
}
*/
import "C"

import (
	"strings"
	"unsafe"
)

// Only the fixed synthetic fixtures are executed as a script. SQLite prepares
// the answer separately, after the read-only policy and limits are installed.
func passes(f fixture, tc example, statement string) bool {
	setup := C.CString("PRAGMA temp_store=MEMORY; " + f.schema + "; INSERT INTO " + f.table + " VALUES " + tc.rows + "; PRAGMA query_only=ON")
	defer C.free(unsafe.Pointer(setup))
	table := C.CString(f.table)
	defer C.free(unsafe.Pointer(table))
	var db *C.sqlite3
	rc := C.open_case(&db, setup)
	if db == nil {
		return false
	}
	defer C.sqlite3_close(db)
	if rc != C.SQLITE_OK || C.restrict_query(db, table) != C.SQLITE_OK {
		return false
	}

	sql := C.CString(statement)
	defer C.free(unsafe.Pointer(sql))
	var stmt *C.sqlite3_stmt
	var tail *C.char
	if C.sqlite3_prepare_v2(db, sql, -1, &stmt, &tail) != C.SQLITE_OK || stmt == nil {
		return false
	}
	defer C.sqlite3_finalize(stmt)
	if C.sqlite3_stmt_readonly(stmt) == 0 || !commentsOnly(C.GoString(tail)) ||
		int(C.sqlite3_column_count(stmt)) != f.columns || !bind(stmt, tc.params) {
		return false
	}

	for _, want := range tc.want {
		if C.sqlite3_step(stmt) != C.SQLITE_ROW {
			return false
		}
		for col, value := range want {
			if !matches(stmt, C.int(col), value) {
				return false
			}
		}
	}
	return C.sqlite3_step(stmt) == C.SQLITE_DONE
}

// SQLite leaves a tail after the first statement. Accept trailing whitespace
// and SQL comments without ever preparing or executing a second statement.
func commentsOnly(tail string) bool {
	for {
		tail = strings.TrimLeft(tail, " \t\r\n\f")
		switch {
		case tail == "":
			return true
		case strings.HasPrefix(tail, "--"):
			_, tail, _ = strings.Cut(tail, "\n")
		case strings.HasPrefix(tail, "/*"):
			_, tail, _ = strings.Cut(tail[2:], "*/")
		default:
			return false
		}
	}
}

func bind(stmt *C.sqlite3_stmt, params map[string]any) bool {
	count := C.sqlite3_bind_parameter_count(stmt)
	for i := C.int(1); i <= count; i++ {
		name := C.GoString(C.sqlite3_bind_parameter_name(stmt, i))
		if len(name) < 2 {
			return false
		}
		var rc C.int
		switch v := params[name[1:]].(type) {
		case int:
			rc = C.sqlite3_bind_int64(stmt, i, C.sqlite3_int64(v))
		case string:
			value := C.CString(v)
			rc = C.bind_text(stmt, i, value)
			C.free(unsafe.Pointer(value))
		default:
			return false
		}
		if rc != C.SQLITE_OK {
			return false
		}
	}
	return true
}

func matches(stmt *C.sqlite3_stmt, col C.int, value any) bool {
	kind := C.sqlite3_column_type(stmt, col)
	switch want := value.(type) {
	case int:
		return (kind == C.SQLITE_INTEGER || kind == C.SQLITE_FLOAT) && float64(C.sqlite3_column_double(stmt, col)) == float64(want)
	case string:
		if kind != C.SQLITE_TEXT {
			return false
		}
		raw := C.sqlite3_column_text(stmt, col)
		return raw != nil && C.GoStringN((*C.char)(unsafe.Pointer(raw)), C.sqlite3_column_bytes(stmt, col)) == want
	}
	return false
}
