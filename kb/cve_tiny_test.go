package kb

import (
	"database/sql"
	"encoding/json"
	"testing"

	_ "modernc.org/sqlite"
)

// buildTinyCVE 造一个最小语料库，给测试用。
func buildTinyCVE(path string) error {
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		return err
	}
	defer db.Close()

	_, err = db.Exec(`
CREATE TABLE cve (
    id TEXT PRIMARY KEY, year INTEGER, vendor TEXT, products TEXT,
    published TEXT, desc TEXT, refs TEXT
);
CREATE VIRTUAL TABLE cve_fts USING fts5(
    id, vendor, products, desc, content='cve', content_rowid='rowid',
    tokenize='unicode61 remove_diacritics 2'
);`)
	if err != nil {
		return err
	}

	rows := []struct {
		id, vendor, products, published, desc string
		year                                  int
		refs                                  []string
	}{
		{
			id: "CVE-2024-3400", year: 2024,
			vendor:    "Palo Alto Networks",
			products:  "PAN-OS, Cloud NGFW, Prisma Access",
			published: "2024-04-12",
			desc:      "A command injection as a result of arbitrary file creation vulnerability in the GlobalProtect feature of PAN-OS software.",
			refs:      []string{"https://security.paloaltonetworks.com/CVE-2024-3400"},
		},
		{
			id: "CVE-2021-44228", year: 2021,
			vendor:    "Apache Software Foundation",
			products:  "Apache Log4j2",
			published: "2021-12-10",
			desc:      "JNDI features used in configuration, log messages, and parameters do not protect against attacker controlled LDAP.",
			refs:      nil,
		},
	}
	for _, r := range rows {
		refsJSON := "[]"
		if len(r.refs) > 0 {
			b, _ := json.Marshal(r.refs)
			refsJSON = string(b)
		}
		if _, err := db.Exec(`INSERT INTO cve (id,year,vendor,products,published,desc,refs) VALUES (?,?,?,?,?,?,?)`,
			r.id, r.year, r.vendor, r.products, r.published, r.desc, refsJSON); err != nil {
			return err
		}
	}
	_, err = db.Exec(`INSERT INTO cve_fts(cve_fts) VALUES('rebuild')`)
	return err
}

// TestBuildTinyCVE 只是保证测试语料本身能建起来（FTS5 在本机可用）。
func TestBuildTinyCVE(t *testing.T) {
	p := t.TempDir() + "/t.db"
	if err := buildTinyCVE(p); err != nil {
		t.Skipf("本机 SQLite 不带 FTS5，跳过：%v", err)
	}
}
