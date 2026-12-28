package dbengine

import "testing"

func TestMySQLQuotingEscapesHostileValues(t *testing.T) {
	if got := MySQLLiteral(`o'brien\`); got != `'o''brien\\'` {
		t.Fatalf("literal = %s", got)
	}
	if got := MySQLIdentifier("a`b"); got != "`a``b`" {
		t.Fatalf("identifier = %s", got)
	}
	if got := mysqlLogin("shop"); got != `'shop'@'%'` {
		t.Fatalf("login = %s", got)
	}
	// "_" is a GRANT wildcard; an unescaped name would also match shopXdb.
	if got := mysqlGrantTarget("shop_db"); got != "`shop\\_db`.*" {
		t.Fatalf("grant target = %s", got)
	}
}

func TestPostgresQuoteHelpers(t *testing.T) {
	if got := PostgresIdentifier(`we"ird`); got != `"we""ird"` {
		t.Fatalf("identifier = %q, want quoted", got)
	}
	if got := PostgresLiteral("o'brien"); got != `'o''brien'` {
		t.Fatalf("literal = %q, want escaped", got)
	}
}
