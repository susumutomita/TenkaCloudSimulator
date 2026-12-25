package kusto

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

// logs is a table of three rows, whose second one has nulls.
func logs(name string) (*Table, error) {
	if name != "Logs" && name != "source" {
		return nil, nil
	}
	at := TimeOf(now)
	rows := [][]any{
		{at, "Error", int64(5), 1.5, map[string]any{"code": int64(500), "tags": []any{"a", "b"}}},
		{at + Time(3600*second), "", nil, nil, nil},
		{at + Time(2*3600*second), "Info", int64(7), 2.5, map[string]any{"code": "x"}},
	}
	return &Table{
		Columns: []Column{{"TimeGenerated", Datetime}, {"Level", String}, {"Size", Int}, {"Load", Real}, {"Detail", Dynamic}},
		Rows: func(yield func([]any) error) error {
			for _, row := range rows {
				if err := yield(row); err != nil {
					return err
				}
			}
			return nil
		},
	}, nil
}

// answer writes a result as name:type,… and one JSON array for each row.
func answer(text string, env Env) (string, error) {
	if env.Budget == nil {
		env.Budget = NewBudget(context.Background(), 1<<26, 1<<24)
	}
	env.Table, env.Now = logs, now
	q, err := Compile(text, env)
	if err != nil {
		return "", err
	}
	var names []string
	for _, c := range q.Columns {
		names = append(names, c.Name+":"+c.Type.String())
	}
	out := []byte(strings.Join(names, ","))
	err = q.Run(func(row []any) error {
		out = append(out, ' ')
		out, err = env.Budget.AppendJSON(out, row, 1<<20)
		return err
	})
	return string(out), err
}

func TestQueries(t *testing.T) {
	for _, c := range []struct{ query, want string }{
		// The operators of one table.
		{`Logs | where Size > 5 | project Level, Twice = Size * 2`, `Level:string,Twice:long ["Info",14]`},
		{`Logs | where isnull(Size) or Level has "error" | count`, `Count:long [2]`},
		{`Logs | extend Size = 1, Load | project-away T*, Detail`, `Level:string,Size:long,Load:real ["Error",1,1.5] ["",1,null] ["Info",1,2.5]`},
		{`Logs | project-keep L* | project-rename Name = Level | take 1`, `Name:string,Load:real ["Error",1.5]`},
		{`Logs | summarize count(), sum(Size), avg(Load), dcount(Level), max(TimeGenerated) by day = bin(TimeGenerated, 1d)`,
			`day:datetime,count_:long,sum_Size:long,avg_Load:real,dcount_Level:long,max_TimeGenerated:datetime ["2030-01-02T00:00:00Z",3,12,2.0,3,"2030-01-02T05:04:05Z"]`},
		{`Logs | where false | summarize count(), max(Size), avg(Load), make_list(Size)`, `count_:long,max_Size:int,avg_Load:real,list_Size:dynamic [0,null,"NaN",[]]`},
		{`Logs | summarize a = maxif(Level, Size > 9), b = minif(Level, Size > 9) | project strlen(a), strcat(b, "!")`, `strlen_a:long,Column1:string [0,"!"]`},
		{`Logs | summarize n = countif(Size > 5) + 1, sumif(Load, Level != "") by empty = isempty(Level) | order by n desc`,
			`empty:bool,n:long,sumif_Load:real [false,2,4.0] [true,1,0.0]`},
		{`Logs | summarize arg_max(Size, *) | project Size, Level`, `Size:int,Level:string [7,"Info"]`},
		{`Logs | summarize make_set(Level), take_any(Level) by isnull(Size)`, `Column1:bool,set_Level:dynamic,Level:string [false,["Error","Info"],"Error"] [true,[""],""]`},
		{`Logs | sort by Size asc | project Size`, `Size:int [null] [5] [7]`},
		{`Logs | top 2 by Size nulls first | project Size`, `Size:int [null] [7]`},
		{`Logs | extend a = 1 | distinct a`, `a:long [1]`},
		{`let T = Logs | where Size > 0; let least = toscalar(T | summarize min(Size)); T | where Size == least | project Size`, `Size:int [5]`},

		// More than one table.
		{`let X = datatable(Key:string, V:long)['a',1,'b',2,'b',3,'c',4]; let Y = datatable(Key:string, W:long)['b',10,'c',20,'c',30,'d',40]; X | join Y on Key`,
			`Key:string,V:long,Key1:string,W:long ["b",2,"b",10] ["c",4,"c",20] ["c",4,"c",30]`},
		{`let X = datatable(K:string, V:long)['a',1,'b',2]; let Y = datatable(L:string, V:long)['b',10,'d',40]; X | join kind=fullouter (Y) on $left.K == $right.L`,
			`K:string,V:long,L:string,V1:long ["a",1,"",null] ["b",2,"b",10] ["",null,"d",40]`},
		{`Logs | join kind=leftanti (print Size = 5) on Size | project Size`, `Size:int [null] [7]`},
		{`Logs | join kind=inner (Logs | project Size) on Size | count`, `Count:long [2]`}, // null is not null
		{`Logs | project Size | union withsource=T (Logs | project Size = "x") | take 4 | where Size_int == 5 or Size_string == "x"`,
			`T:string,Size_int:int,Size_string:string ["Logs",5,""] ["Logs",null,"x"]`},
		{`range x from 1 to 5 step 2 | where x in ((range y from 3 to 9 step 1))`, `x:long [3] [5]`},

		// Values. Most of these are examples of the documentation.
		{`print 1 + 2 * 3, 5 / 2, 5 / 2.0, -5 % 3, 1 / 0, 1h + 30m, datetime(2030-01-02) - 1d, 1d / 1h`,
			`print_0:long,print_1:long,print_2:real,print_3:long,print_4:long,print_5:timespan,print_6:datetime,print_7:real [7,2,2.5,1,null,"01:30:00","2030-01-01T00:00:00Z",24.0]`},
		{`print int(null) == 1, int(null) != 1, int(null) == int(null), 5 between (1 .. 5), "a" in~ ("A", "b"), "x" !in ("y")`,
			`print_0:bool,print_1:bool,print_2:bool,print_3:bool,print_4:bool,print_5:bool [false,true,null,true,true,true]`},
		{`print "North America" has "north", "North America" has "amer", "North America" hasprefix "amer", "abc" contains_cs "B", "a-b" !has "b", "x1" matches regex @"^\w\d$", "a b" has_any ("c", "B")`,
			`print_0:bool,print_1:bool,print_2:bool,print_3:bool,print_4:bool,print_5:bool,print_6:bool [true,false,true,false,false,true,true]`},
		{`Logs | take 1 | project a = tolong(Detail.code) + 1, b = tostring(Detail.tags[1]), c = Detail["none"], d = array_length(Detail.tags), Detail`,
			`a:long,b:string,c:dynamic,d:long,Detail:dynamic [501,"b",null,2,{"code":500,"tags":["a","b"]}]`},
		{`print substring("123456", 1, 2), substring("123456", -2), strcat("a", 1, true), split("a_b", "_"), split("a_b", "_", 1), indexof("abcdefg", "cde"), indexof("abcabc", "a", 1), strlen("日本"), trim(@"-+", "--a-b--")`,
			`print_0:string,print_1:string,print_2:string,print_3:dynamic,print_4:dynamic,print_5:long,print_6:long,print_7:long,print_8:string ["23","56","a1true",["a","b"],["b"],2,3,2,"a-b"]`},
		{`print countof("aaa", "aa"), countof("aaa", "a+", "regex"), extract("x=([0-9.]+)", 1, "hello x=45.6|wo", typeof(real)), replace_regex("a1b2", @"(\w)(\d)", @"\2\1$1"), replace_string("aXbX", "X", "--"), toupper("é")`,
			`print_0:long,print_1:long,print_2:real,print_3:string,print_4:string,print_5:string [2,1,45.6,"1a$12b$1","a--b--","É"]`},
		{`print round(2.15, 1), round(-50.55, -2), round(21.5, -1), bin(4.5, 1), bin(-5, 3), bin(16d, 7d), log(0), sqrt(-1), abs(-3)`,
			`print_0:real,print_1:real,print_2:real,print_3:real,print_4:long,print_5:timespan,print_6:real,print_7:real,print_8:long [2.2,-100.0,20.0,4.0,-6,"14.00:00:00","-Infinity",null,3]`},
		{`print tostring(1e6), strcat(1234567.5), tostring(1e15), tostring(0.00001), tostring(-0.0001), 1e6`,
			`print_0:string,print_1:string,print_2:string,print_3:string,print_4:string,print_5:real ["1000000.0","1234567.5","1e+15","1e-05","-0.0001",1000000.0]`},
		{`print iff(1 > 2, "a", "b"), case(false, 1, true, 2.5, 3), coalesce(tolong("x"), 42), max_of(1, 3, 2), parse_json("{\"a\": [1]}").a[0], parse_json("no json")`,
			`print_0:string,print_1:real,print_2:long,print_3:long,print_4:dynamic,print_5:dynamic ["b",2.5,42,3,1,"no json"]`},
		{`print now(), ago(1h), startofweek(now()), endofmonth(now()), dayofweek(now()), hourofday(now()), datetime_add('month', -15, datetime(2017-01-01)), datetime_add('month', 1, datetime(2030-01-31)), format_datetime(now(), "yyyy-MM-dd [HH:mm:ss.fff tt]")`,
			`print_0:datetime,print_1:datetime,print_2:datetime,print_3:datetime,print_4:timespan,print_5:int,print_6:datetime,print_7:datetime,print_8:string ["2030-01-02T03:04:05Z","2030-01-02T02:04:05Z","2029-12-30T00:00:00Z","2030-01-31T23:59:59.9999999Z","3.00:00:00",3,"2015-10-01T00:00:00Z","2030-02-28T00:00:00Z","2030-01-02 [03:04:05.000 AM]"]`},
		{`print datetime_diff('week', datetime(2017-10-30 23:59), datetime(2017-09-30 23:00:00)), datetime_diff('hour', datetime(2017-10-30 01:00), datetime(2017-10-30 23:59)), datetime_part('week_of_year', datetime(2030-01-02)), todatetime("2030-01-02T03:04:05+09:00"), totimespan("1.02:03:04.5")`,
			`print_0:long,print_1:long,print_2:int,print_3:datetime,print_4:timespan [5,-22,1,"2030-01-01T18:04:05Z","1.02:03:04.5000000"]`},
	} {
		if got, err := answer(c.query, Env{}); err != nil || got != c.want {
			t.Errorf("%s\n got %s (%v)\nwant %s", c.query, got, err, c.want)
		}
	}
}

func TestRefusals(t *testing.T) {
	for _, c := range []struct {
		query, want string
		syntax      bool
	}{
		{"Logs\n| where Size >", "line 2, column 15: the query ends", true},
		{`Logs | where`, "line 1, column 13", true},
		{`Logs | frobnicate`, "column 8: 'frobnicate' is no operator", true},
		{`Logs | mv-expand Detail`, "the operator 'mv-expand' is not supported by the simulator", false},
		{`Logs | extend x = percentile(Size, 5)`, "column 19: the function 'percentile' is not supported", false},
		{`Missing | take 1`, "there is no table with the name 'Missing'", false},
		{`Logs | project Nothing`, "column 16: there is no column", false},
		{`Logs | where Level > "a"`, "strcmp()", false},
		{`Logs | where Size == "5"`, "types int and string", false},
		{`Logs | summarize count() by Detail`, "cannot group by the type dynamic", false},
		{`Logs | summarize Size`, "must stand in an aggregate function", false},
		{`Logs | project a = 1, a = 2`, "two columns with the name 'a'", false},
		{`Logs | join (Logs) on Level == Level`, "$left.Name == $right.Name", false},
		{`print x = 1 | join (print y = 1) on x`, "$right has no column", false},
		{`Logs | where Level matches regex Level`, "does not depend on a row", false},
		{`Logs | join (print Level = 1) on Level`, "cannot compare the types string and long", false},
		{`print "a" matches regex "((a{1000}){1000}){1000}"`, "regular expression", false},
		{`print "a" matches regex "a{999}b{999}c{999}"`, "too large", false},
		{`print s = "` + strings.Repeat("a", 1000) + `"` + strings.Repeat(` | extend s = strcat(s, s)`, 11), string(errLong), false},
		{`Logs | extend n = countof(Level, "a", Level)`, "or \"regex\"", false},
		{`print x = 9223372036854775807 + 1`, "outside of the range", false},
		{`let f = (a:long) { a }; print f(1)`, "functions and views", false},
		{`workspace("other").Logs`, "the function 'workspace' is not supported", false},
		{`Logs | project-away *`, "no column left", false},
		{`print ` + strings.Repeat("(", 500) + "1", "nested more than", true},
		{`print ['` + strings.Repeat("a", 1025) + `'] = 1`, "a name has at most 1024 characters", false},
		{`Logs | project-away ` + strings.Repeat("a*", 600), "a name has at most 1024 characters", false},
	} {
		_, err := answer(c.query, Env{})
		var refused *Error
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), c.want) || refused.Syntax != c.syntax {
			t.Errorf("%.80s: %v, want %s", c.query, err, c.want)
		}
	}
	// A transformation sees one row at a time.
	transform := Env{Transform: true}
	if got, err := answer(`source | where Size > 5 | project Level = toupper(Level)`, transform); err != nil || got != `Level:string ["INFO"]` {
		t.Errorf("transformation: %s (%v)", got, err)
	}
	for _, query := range []string{`source | summarize count()`, `source | join (source) on Size`, `source | take 1`, `source | extend a = toscalar(source | project Size)`, `source | where Size in (source)`, `source | extend a = replace_regex(Level, "a", "b")`,
		`source | where Size between (1 .. 5)`, `source | where Level in~ ("a")`, `source | where Level has_any ("a")`, `source | where Level hasprefix "a"`, `source | extend a = dynamic([1])`} {
		if _, err := answer(query, transform); err == nil {
			t.Errorf("the transformation %q passes", query)
		}
	}
}

// Every way to make much from a short query must end by the budget, and soon.
func TestBudget(t *testing.T) {
	doubled := "let a0 = Logs;"
	for i := range 60 {
		doubled += fmt.Sprintf("let a%d = a%d | union a%[2]d;", i+1, i)
	}
	joined := func(first string) string {
		text := "let a0 = " + first + ";"
		for i := range 60 {
			text += fmt.Sprintf("let a%d = a%d | join kind=leftsemi a%[2]d on x;", i+1, i)
		}
		return text + "a60 | count"
	}
	// Most of a long wanted text is compared at every 16th byte.
	near := `let t = replace_string("` + strings.Repeat("s", 1000) + `", "s", "` + strings.Repeat("a", 15) + strings.Repeat("b", 1) + strings.Repeat("a", 984) + `"); let w = strcat(substring(t, 0, 500000), "c"); range x from 1 to 1000 step 1 | extend `
	long := `print s = "` + strings.Repeat("a", 1000) + `"` + strings.Repeat(` | extend s = strcat(s, s)`, 9)
	for _, query := range []string{
		`range x from 1 to 9000000000 step 1 | count`,
		`range x from 1 to 100000 step 1 | extend k = 1 | join kind=inner (range y from 1 to 100000 step 1 | extend k = 1) on k | count`,
		`range x from 1 to 9000000000 step 1 | sort by x`,
		`range x from 1 to 9000000000 step 1 | summarize dcount(x)`,
		`range x from 1 to 9000000000 step 1 | summarize make_list(x)`,
		`range x from 1 to 9000000000 step 1 | distinct x`,
		doubled + "a60 | count",
		joined("print x = 1 | take 0"),
		joined("range x from 2 to 1 step 1"),
		joined("datatable(x:long)[]"),
		near + `n = countof(t, w)`,
		near + `n = indexof(t, w)`,
		near + `n = array_length(split(t, w))`,
		near + `n = strlen(replace_string(t, w, "x"))`,
		near + `n = t contains_cs w`,
		near + `n = t has_cs w`,
		`let s = replace_string("` + strings.Repeat("a", 1000) + `", "a", "` + strings.Repeat("b", 1000) + `"); print ` + strings.Repeat(`replace_regex("x", "y", s), `, 99) + "1",
		`let s = replace_string("` + strings.Repeat("a", 1000) + `", "a", "bbbbbbbbbb"); print extract("` + strings.Repeat("()", 400) + `(?:.?){200}", 0, s)`,
		`let a = "` + strings.Repeat("a", 1000) + `"; print ` + strings.Repeat(`replace_string(a, "a", a), `, 99) + "1",
		`print a = "` + strings.Repeat("a", 1000) + `" | project ` + strings.Repeat(`replace_string(a, "a", a), `, 99) + "1",
		long + ` | extend s = strcat(s, s, s)`,
		long + ` | extend n = countof(s, "a?a?a?a?a?a?a?a?a?a?", "regex")`,
		long + ` | extend r = replace_regex(s, "a", @"\0\0\0\0\0\0\0\0\0\0")`,
		long + ` | extend r = replace_string(s, "a", s)`,
		long + ` | extend j = pack_array(s, s, s, s) | extend j = pack_array(j, j, j, j) | extend n = strlen(tostring(j))`,
		long + ` | extend k = 1 | join kind=inner (range x from 1 to 10000 step 1 | extend k = 1) on k | extend n = indexof(s, strcat("b", x))`,
		`range x from 1 to 9000000000 step 1 | extend s = strcat(x, "a") | extend s = strcat(s, s) | summarize make_set(s) by x % 1000`,
	} {
		start := time.Now()
		if _, err := answer(query, Env{}); err != ErrWork && err != ErrMemory && (err == nil || !strings.Contains(err.Error(), string(errLong))) {
			t.Errorf("… %s ends with %v", query[max(0, len(query)-120):], err)
		}
		if spent := time.Since(start); spent > 5*time.Second {
			t.Errorf("%.120s took %s", query[max(0, len(query)-120):], spent)
		}
	}
	// What is kept at one time has a limit of its own.
	some := `let a = "` + strings.Repeat("a", 999) + `"; `
	for query, want := range map[string]error{
		`range x from 1 to 9999 step 1 | sort by x`:                                                 ErrMemory,
		`range x from 1 to 9999 step 1 | distinct x`:                                                ErrMemory,
		`range x from 1 to 9999 step 1 | summarize count() by x`:                                    ErrMemory,
		`range x from 1 to 9999 step 1 | summarize make_list(x)`:                                    ErrMemory,
		some + `print ` + strings.Repeat(`strcat(1, a), `, 99) + `1`:                                ErrMemory,
		some + `range x from 1 to 1 step 1 | project ` + strings.Repeat(`strcat(x, a), `, 99) + `x`: ErrMemory,
		`datatable(['` + strings.Repeat("a", 999) + `']:long)[]` + strings.Repeat(` | take 1`, 99):  ErrMemory,
		// The strings of one row are gone with it.
		some + `range x from 1 to 999 step 1 | extend s = strcat(x, a) | summarize s = max(s) by y = x % 2 | extend s = strcat(s, y) | count`: nil,
	} {
		if _, err := answer(query, Env{Budget: NewBudget(context.Background(), 1<<40, 1<<16)}); err != want {
			t.Errorf("… %s ends with %v", query[max(0, len(query)-120):], err)
		}
	}
	// The writer stops at the limit, also when each byte becomes six.
	if _, err := appendText(nil, strings.Repeat("\x01", 100), 200); err != ErrMemory {
		t.Errorf("a long JSON text ends with %v", err)
	}
	// The name of a member of a member of a member does not grow for ever.
	made, err := Compile(`let s = replace_string("`+strings.Repeat("a", 1000)+`", "a", "`+strings.Repeat("b", 1000)+`"); datatable(d:dynamic)[] | project d[s][s][s][s], d.a.b, d["`+strings.Repeat("a", 1021)+`"], d["`+strings.Repeat("a", 1022)+`"].c`, Env{Budget: NewBudget(context.Background(), 1<<30, 1<<26)})
	if err != nil {
		t.Fatal(err)
	}
	names := []int{}
	for _, column := range made.Columns {
		names = append(names, len(column.Name))
	}
	if fmt.Sprint(names) != "[7 5 1023 7]" {
		t.Errorf("the names have the lengths %v", names)
	}
	// Lines of a log with several groups are cheap enough to take them apart.
	line := `range x from 1 to 600 step 1 | extend s = strcat("10.0.0.1 - user [10/Oct/2000:13:55:36 -0700] \"GET /` + strings.Repeat("a", 60) + ` HTTP/1.0\" 200 ", x) | extend ` + strings.TrimSuffix(strings.Repeat(`strlen(extract(@'^(\S+) \S+ \S+ \[([^\]]+)\] "(\S+) (\S+) [^"]*" (\d+) (\d+)', 4, s)), `, 5), ", ") + ` | count`
	if got, err := answer(line, Env{Budget: NewBudget(context.Background(), 1<<27, 1<<26)}); err != nil || got != "Count:long [600]" {
		t.Errorf("lines of a log: %s (%v)", got, err)
	}
	nested := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }
	for query, want := range map[string]error{
		`print strlen(tostring(parse_json("` + nested(100) + `")))`:              nil,
		`print strlen(tostring(parse_json("` + nested(101) + `")))`:              ErrNested,
		`print array_length(parse_json("` + nested(103) + `"))`:                  ErrNested,
		`print array_length(parse_json("` + nested(20000) + `"))`:                ErrNested,
		`print strlen(tostring(parse_json("` + strings.Repeat("[", 103) + `")))`: nil,
		`print strlen(tostring(parse_json("[\"\\\"` + nested(103) + `\"]")))`:    nil,
	} {
		if _, err := answer(query, Env{}); err != want {
			t.Errorf("%.120s ends with %v", query, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := answer(`range x from 1 to 9000000000 step 1 | count`, Env{Budget: NewBudget(ctx, 1<<40, 1<<40)}); err != context.Canceled {
		t.Errorf("a cancelled query ends with %v", err)
	}
}
