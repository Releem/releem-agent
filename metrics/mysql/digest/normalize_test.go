package digest

import "testing"

func TestNormalize(t *testing.T) {
	cases := []struct{ in, want string }{
		{"select * from t where id = 1", "SELECT * FROM `t` WHERE `id` = ?"},
		{"SELECT * FROM t WHERE id = ?", "SELECT * FROM `t` WHERE `id` = ?"},
		{"select a,b from db1.t1 where x in (1, 2, 3)", "SELECT `a` , `b` FROM `db1` . `t1` WHERE `x` IN (...)"},
		{"select 1 from t where x in (?,?,?)", "SELECT ? FROM `t` WHERE `x` IN (...)"},
		{"select 1 from t where x in (select y from u)", "SELECT ? FROM `t` WHERE `x` IN ( SELECT `y` FROM `u` )"},
		{"insert into t (a,b) values (1,'x'),(2,'y'),(3,NULL)", "INSERT INTO `t` ( `a` , `b` ) VALUES (...)"},
		{"insert into t values (?, ?)", "INSERT INTO `t` VALUES (...)"},
		{"insert into t values (1, now())", "INSERT INTO `t` VALUES ( ? , NOW ( ) )"},
		{"select count(*) from t", "SELECT COUNT ( * ) FROM `t`"},
		{"select * from t where a = -5 and b > +3.5e2", "SELECT * FROM `t` WHERE `a` = ? AND `b` > ?"},
		{"select a - 1 from t", "SELECT `a` - ? FROM `t`"},
		{"select -1", "SELECT ?"},
		{"select 'it''s', \"q\\\"x\", _utf8mb4'abc', N'xyz', X'ff', 0xFF, b'101', 0b11", "SELECT ? , ? , ? , ? , ? , ? , ? , ?"},
		{"select /* hint */ a -- trailing\n from t # comment\n where b=1", "SELECT `a` FROM `t` WHERE `b` = ?"},
		{"select /*+ MAX_EXECUTION_TIME(1000) */ a from t", "SELECT `a` FROM `t`"},
		{"select /*!40001 SQL_NO_CACHE */ a from t", "SELECT SQL_NO_CACHE `a` FROM `t`"},
		{"select `select` from `t`", "SELECT `select` FROM `t`"},
		{"select t.select from t", "SELECT `t` . `select` FROM `t`"},
		{"select a from t where b <=> 1 and c != 2 and d <> 3 and e >= 4", "SELECT `a` FROM `t` WHERE `b` <=> ? AND `c` != ? AND `d` <> ? AND `e` >= ?"},
		{"select a from t where b=-1", "SELECT `a` FROM `t` WHERE `b` = ?"},
		{"select @x, @@session.sql_mode", "SELECT @x , @@session.sql_mode"},
		{"select a from t limit 10, 20", "SELECT `a` FROM `t` LIMIT ? , ?"},
		{"  SELECT\n\ta\tFROM  t  ", "SELECT `a` FROM `t`"},
		{"select 1abc from t", "SELECT `1abc` FROM `t`"},
		{"select a->>'$.x' from t", "SELECT `a` ->> ? FROM `t`"},
		{"select date, status from t where year(d) = 2024", "SELECT `date` , `status` FROM `t` WHERE YEAR ( `d` ) = ?"},
		{"", ""},
		{"select 'unterminated", "SELECT ?"},
	}
	for _, c := range cases {
		got := string(Normalize(nil, []byte(c.in)))
		if got != c.want {
			t.Errorf("Normalize(%q)\n got: %q\nwant: %q", c.in, got, c.want)
		}
	}
}

func TestHashStableAcrossFormatting(t *testing.T) {
	_, h1 := NormalizeAndHash(nil, "db", []byte("select * from t where id = 1"))
	_, h2 := NormalizeAndHash(nil, "db", []byte("SELECT *\nFROM t WHERE id=?"))
	_, h3 := NormalizeAndHash(nil, "db2", []byte("select * from t where id = 1"))
	if h1 != h2 {
		t.Fatalf("same statement, different hashes: %x %x", h1, h2)
	}
	if h1 == h3 {
		t.Fatalf("different schema must change the hash")
	}
}

func TestNormalizeAppendsToDst(t *testing.T) {
	dst := []byte("prefix:")
	got := string(Normalize(dst, []byte("select 1")))
	if got != "prefix:SELECT ?" {
		t.Fatalf("got %q", got)
	}
}

func TestNormalizeCapsLength(t *testing.T) {
	long := make([]byte, 0, MaxDigestLen*3)
	long = append(long, "select "...)
	for len(long) < MaxDigestLen*2 {
		long = append(long, "col_name_x, "...)
	}
	long = append(long, "y from t"...)
	got := Normalize(nil, long)
	if len(got) > MaxDigestLen {
		t.Fatalf("digest length %d exceeds cap", len(got))
	}
}

func TestNormalizeZeroAlloc(t *testing.T) {
	q := []byte("SELECT o.id, o.total FROM orders o JOIN users u ON u.id = o.user_id WHERE u.email = 'a@b.c' AND o.status IN (1,2,3) ORDER BY o.created_at DESC LIMIT 20")
	buf := make([]byte, 0, 1024)
	allocs := testing.AllocsPerRun(100, func() {
		buf = Normalize(buf[:0], q)
	})
	if allocs != 0 {
		t.Fatalf("Normalize allocates %v times per run", allocs)
	}
}

func FuzzNormalize(f *testing.F) {
	for _, s := range []string{"select 1", "select * from t where a in (1,2)", "/*!", "'", "`", "-- ", "insert into t values (1),(", "_x'", "0x", "@@"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		out := Normalize(nil, []byte(s))
		if len(out) > MaxDigestLen {
			t.Fatalf("too long: %d", len(out))
		}
		// Normalizing a digest again must be stable (idempotent).
		again := Normalize(nil, out)
		if string(Normalize(nil, again)) != string(again) {
			t.Fatalf("not stable: %q -> %q", out, again)
		}
	})
}

var benchQueries = [][]byte{
	[]byte("SELECT * FROM users WHERE id = ?"),
	[]byte("SELECT o.id, o.total, o.created_at FROM orders o JOIN users u ON u.id = o.user_id WHERE u.email = ? AND o.status IN (?,?,?) ORDER BY o.created_at DESC LIMIT 20"),
	[]byte("INSERT INTO events (user_id, kind, payload, created_at) VALUES (?, ?, ?, ?), (?, ?, ?, ?), (?, ?, ?, ?)"),
}

func BenchmarkNormalizeAndHash(b *testing.B) {
	buf := make([]byte, 0, 4096)
	for i := 0; i < b.N; i++ {
		q := benchQueries[i%len(benchQueries)]
		buf, _ = NormalizeAndHash(buf[:0], "shop", q)
	}
}

func TestSubstitute(t *testing.T) {
	got, ok := Substitute([]byte("select * from t where a = ? and b = '?' /* ? */ and c in (?, ?)"), []string{"1", "'x'", "NULL"})
	if !ok || got != "select * from t where a = 1 and b = '?' /* ? */ and c in ('x', NULL)" {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := Substitute([]byte("select ?"), nil); ok {
		t.Fatal("placeholder count mismatch must fail")
	}
	if CountPlaceholders([]byte("select ?, '?', `?`, ?")) != 2 {
		t.Fatal("CountPlaceholders")
	}
}
