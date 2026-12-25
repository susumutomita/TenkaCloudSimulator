package catalog

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// Most expressions are examples of the AWS IoT SQL reference.
func TestIoTRuleSQLSelectsWhatTheReferenceDocuments(t *testing.T) {
	const reading = `{"color":{"red":255,"green":0},"temperature":27.50,"n":10.0,"s":"40","list":[1,2,3],"big":12345678901234567890,"value":7,"no":null}`
	twice := "x"
	for range 5 {
		twice = "concat(" + twice + ", " + twice + ")"
	}
	for _, c := range []struct{ sql, payload, want string }{
		{`SELECT * FROM 'a/b'`, "\xff\x00", "\xff\x00"},
		{`SELECT *, 15 AS speed FROM 'a/b'`, `{"x":1}`, `{"speed":15,"x":1}`},
		{`SELECT *, 15 AS speed FROM 'a/b'`, "", `{"speed":15}`},
		{`SELECT *, 15 AS speed FROM 'a/b'`, "\xff", "error"},
		{`SELECT * AS message FROM 'a/b'`, `{"x":1}`, `{"message":{"x":1}}`},
		{`SELECT color.red AS color.r, temperature, gone FROM 'a/b'`, reading, `{"color":{"r":255},"temperature":27.50}`},
		{`SELECT VALUE color.green FROM 'a/b'`, reading, `0`},
		{`SELECT value FROM 'a/b'`, reading, `{"value":7}`},
		{`SELECT VALUE gone FROM 'a/b'`, reading, ``},
		{`SELECT big + 1 AS big, 7 / 2 AS i, 7 / 2.5 AS d, -7 % 4 AS m, s * 2 AS s, 1 / 0 AS z, 'a' + 1 AS t FROM 'a/b'`, reading, `{"big":12345678901234567891,"d":2.8,"i":3,"m":-3,"s":80,"t":"a1"}`},
		{`SELECT 2 + 3 * 4 - 1 AS a, (2 + 3) * 4 AS b, n / 4 AS c FROM 'a/b'`, reading, `{"a":13,"b":20,"c":2}`},
		{`SELECT temperature FROM 'a/b' WHERE temperature > 27 AND NOT color.red < s`, reading, `{"temperature":27.50}`},
		{`SELECT temperature FROM 'a/b' WHERE gone > 27 OR true`, reading, "skipped"},
		{`SELECT temperature FROM 'a/b' WHERE s = 40`, reading, "skipped"},
		{`SELECT temperature FROM 'a/b' WHERE gone <> 40`, reading, "skipped"},
		{`SELECT temperature FROM 'a/b' WHERE 40 <> gone`, reading, "skipped"},
		{`SELECT x * 1 AS n, s * 1 AS s FROM 'a/b' WHERE x <> y AND x = x`, `{"x":1e400,"y":2e400,"s":"` + strings.Repeat("9", iotNumberBytes+1) + `"}`, `{}`},
		{`SELECT temperature FROM 'a/b' WHERE s <> 40 AND no <> no AND list = list`, reading, "skipped"},
		{`SELECT temperature FROM 'a/b' WHERE 'true'`, reading, `{"temperature":27.50}`},
		{`SELECT topic(2) AS d, topic() AS t, topic(9) AS x, clientid() AS c, timestamp() AS ts, accountid() AS a FROM 'a/b'`, reading, `{"a":"000000000000","c":"sensor","d":"b","t":"a/b","ts":1000}`},
		{`SELECT encode(*, 'base64') AS data FROM 'a/b'`, "Hi", `{"data":"SGk="}`},
		{`SELECT decode(p, 'base64').t AS t, decode('SGk=', 'base64') AS s, decode('%', 'base64') AS n FROM 'a/b'`, `{"p":"eyJ0IjoyfQ=="}`, `{"n":null,"s":"Hi","t":2}`},
		{`SELECT get(list, 1) AS a, get(list, 9) AS b, get('abc', 1) AS c, get(color, 'red') AS d FROM 'a/b'`, reading, `{"a":2,"c":"b","d":255}`},
		{`SELECT substring('012345', 2.7, 4) AS a, substring('012345', -3) AS b, length('hi') AS c, isNull(no) AS d, isUndefined(no) AS e FROM 'a/b'`, reading, `{"a":"23","b":"012345","c":2,"d":true,"e":false}`},
		{`SELECT concat('a', 1) AS a, concat(list, 4) AS b, upper('é') + trim(' x ') AS c, round(-1.5) AS d, floor(1.9) AS e, abs(-4) AS f FROM 'a/b'`, reading, `{"a":"a1","b":[1,2,3,4],"c":"Éx","d":-2,"e":1,"f":4}`},
		{`SELECT ` + twice + ` AS x FROM 'a/b'`, `{"x":["` + strings.Repeat("a", 60000) + `"]}`, "error"},
		{`SELECT replace('` + strings.Repeat("a", 2000) + `', '', '` + strings.Repeat("b", 2000) + `') AS x FROM 'a/b'`, "{}", "error"},
	} {
		s, err := iotParseSQL(c.sql, iotSQL2016)
		if err != nil {
			t.Errorf("%s: %v", c.sql, err)
			continue
		}
		out, selected, err := s.result(&iotEval{payload: []byte(c.payload), document: iotJSONValue([]byte(c.payload)), topic: "a/b", client: "sensor", account: "000000000000", now: time.UnixMilli(1000), v2016: true})
		got := string(out)
		if err != nil {
			got = "error"
		} else if !selected {
			got = "skipped"
		}
		if got != c.want {
			t.Errorf("%.120s = %q, want %q", c.sql, got, c.want)
		}
	}
	if got, err := iotTemplate("dev/${upper(id)}/${gone}${1 + 1}", iotSQL2015, &iotEval{document: map[string]any{"id": "a", "n": json.Number("1")}}); got != "dev/A/2" || err != nil {
		t.Errorf("template: %q, %v", got, err)
	}
}

func TestIoTRuleSQLRefusesWhatItCannotRun(t *testing.T) {
	for _, sql := range []string{
		"", "SELECT", "SELECT * FROM a", "SELECT * FROM 'a/#/b'", "SELECT * FROM '$aws/things/x/shadow/update'", "SELECT 1 FROM 'a'", "SELECT a.b + 1 FROM 'a'",
		"SELECT CASE a WHEN 1 THEN 2 END AS x FROM 'a'", "SELECT (SELECT VALUE a FROM b) AS x FROM 'a'", "SELECT * FROM 'a' WHERE 1 IN [1]", "SELECT {'a': 1} AS x FROM 'a'",
		"SELECT aws_lambda('x', *) AS x FROM 'a'", "SELECT topic(1, 2) AS x FROM 'a'", "SELECT decode(a, 'proto') AS x FROM 'a'", "SET @a = 1 SELECT @a FROM 'a'", "SELECT * FROM 'a' LIMIT 1", "SELECT * FROM 'a' WHERE topic(",
		"SELECT " + strings.Repeat("(", 40) + "1" + strings.Repeat(")", 40) + " AS x FROM 'a'", "SELECT 1" + strings.Repeat("+1", 300) + " AS x FROM 'a'",
	} {
		var refused *fault
		if _, err := iotParseSQL(sql, iotSQL2016); !errors.As(err, &refused) || refused.code != "SqlParseException" {
			t.Errorf("%.80s: %v", sql, err)
		}
	}
	if _, err := iotParseSQL("SELECT length('a') AS n FROM 'a'", iotSQL2015); err == nil {
		t.Error("a function of 2016-03-23 was taken in 2015-10-08")
	}
	for _, text := range []string{"${", "${a", "${a b}", "${}"} {
		if _, err := iotTemplate(text, iotSQL2016, nil); err == nil {
			t.Errorf("template %q was taken", text)
		}
	}
}
