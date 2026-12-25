package mainframe

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

const payroll = `
       IDENTIFICATION DIVISION.
       PROGRAM-ID. PAYROLL.
      * Pays the hours of each employee and reports the total.
       ENVIRONMENT DIVISION.
       INPUT-OUTPUT SECTION.
       FILE-CONTROL.
           SELECT HOURS-FILE ASSIGN TO UT-S-HOURS
               FILE STATUS IS WS-STATUS.
           SELECT PAY-FILE ASSIGN TO PAYOUT.
           SELECT REPORT-FILE ASSIGN TO REPORT1.
       DATA DIVISION.
       FILE SECTION.
       FD  HOURS-FILE RECORDING MODE IS F.
       01  HOURS-RECORD.
           05  HR-EMPLOYEE        PIC X(6).
           05  HR-HOURS           PIC 9(3)V9.
           05  HR-RATE            PIC 9(3)V99.
           05  FILLER             PIC X(65).
       FD  PAY-FILE.
       01  PAY-RECORD.
           05  PR-EMPLOYEE        PIC X(6).
           05  PR-GROSS           PIC S9(7)V99 COMP-3.
           05  PR-CLASS           PIC X.
       FD  REPORT-FILE.
       01  REPORT-LINE            PIC X(60).
       WORKING-STORAGE SECTION.
       01  WS-STATUS              PIC XX.
           88  AT-THE-END         VALUE "10".
       01  WS-TOTALS.
           05  WS-COUNT           PIC S9(4) COMP VALUE ZERO.
           05  WS-TOTAL           PIC S9(9)V99 VALUE 0.
           05  WS-GROSS           PIC S9(7)V99.
       01  WS-CLASSES VALUE "LMH".
           05  WS-CLASS           PIC X OCCURS 3 TIMES INDEXED BY CX.
       01  WS-DETAIL.
           05  WD-EMPLOYEE        PIC X(8).
           05  WD-GROSS           PIC $$$,$$9.99-.
           05  FILLER             PIC X(2) VALUE SPACES.
           05  WD-NOTE            PIC X(12).
       LINKAGE SECTION.
       01  LS-PARM.
           05  LS-LENGTH          PIC S9(4) COMP.
           05  LS-LIMIT           PIC 9(4).
       PROCEDURE DIVISION USING LS-PARM.
       0000-MAIN.
           OPEN INPUT HOURS-FILE OUTPUT PAY-FILE REPORT-FILE
           PERFORM 1000-READ
           PERFORM 2000-PAY THRU 2000-EXIT UNTIL AT-THE-END
           CLOSE HOURS-FILE PAY-FILE REPORT-FILE
           DISPLAY "PAID " WS-COUNT " TOTAL " WS-TOTAL
           IF WS-COUNT = 0 OR > 100
               MOVE 8 TO RETURN-CODE
           ELSE
               IF WS-TOTAL > LS-LIMIT MOVE 4 TO RETURN-CODE END-IF
           END-IF.
           STOP RUN.
       1000-READ.
           READ HOURS-FILE AT END CONTINUE END-READ.
       2000-PAY.
           IF HR-HOURS IS NOT NUMERIC GO TO 2000-NEXT.
           COMPUTE WS-GROSS ROUNDED = HR-HOURS * HR-RATE
           IF HR-HOURS > 40
               COMPUTE WS-GROSS ROUNDED =
                   (40 + (HR-HOURS - 40) * 1.5) * HR-RATE
           END-IF
           EVALUATE TRUE
               WHEN WS-GROSS < 500 SET CX TO 1
               WHEN WS-GROSS < 1000 SET CX TO 2
               WHEN OTHER SET CX TO 3
           END-EVALUATE
           ADD 1 TO WS-COUNT
           ADD WS-GROSS TO WS-TOTAL
           MOVE HR-EMPLOYEE TO PR-EMPLOYEE WD-EMPLOYEE
           MOVE WS-GROSS TO PR-GROSS WD-GROSS
           MOVE WS-CLASS(CX) TO PR-CLASS
           MOVE SPACES TO WD-NOTE
           STRING "CLASS " WS-CLASS(CX) DELIMITED BY SIZE INTO WD-NOTE
           WRITE PAY-RECORD
           WRITE REPORT-LINE FROM WS-DETAIL.
       2000-NEXT.
           PERFORM 1000-READ.
       2000-EXIT.
           EXIT.
`

const payrollJob = `//PAYJOB   JOB (ACCT),'PAYROLL',CLASS=A,MSGCLASS=X
//         SET HLQ=DEMO
//CLEAN    EXEC PGM=IDCAMS
//SYSPRINT DD SYSOUT=*
//SYSIN    DD *
  DELETE DEMO.PAY.OUT
  IF LASTCC = 8 THEN -
     SET MAXCC = 0
/*
//SORT     EXEC PGM=FDSSORT
//SORTIN   DD DSN=&HLQ..HOURS,DISP=SHR
//SORTOUT  DD DSN=&&SORTED,DISP=(NEW,PASS)
//SYSIN    DD *
  SORT FIELDS=(1,6,CH,A)
  OMIT COND=(1,1,CH,EQ,C'#')
/*
//PAY      EXEC PGM=PAYROLL,PARM='&LIMIT',COND=(0,NE)
//HOURS    DD DSN=&&SORTED,DISP=(OLD,DELETE)
//PAYOUT   DD DSN=&HLQ..PAY.OUT,DISP=(NEW,CATLG,DELETE),
//            SPACE=(TRK,(1,1)),DCB=(RECFM=FB,LRECL=12)
//REPORT1  DD SYSOUT=*
//SYSOUT   DD SYSOUT=*
//         IF (PAY.RC > 4) THEN
//NOTIFY   EXEC PGM=IEFBR14
//         ENDIF
`

func records(length int, lines ...string) *DataSet {
	d := &DataSet{Length: length}
	for _, line := range lines {
		d.Data = appendFixed(d.Data, []byte(line), length)
	}
	return d
}

type library map[string]string

func (l library) job(t *testing.T, jcl string, data map[string]*DataSet) Job {
	t.Helper()
	programs := NewLibrary(l, l)
	if err := programs.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	return Job{JCL: jcl, Programs: NewLibrary(l, l), Now: time.Unix(0, 0), Load: func(name string) (*DataSet, error) { return data[name], nil }}
}

func runJob(t *testing.T, job Job) Result {
	t.Helper()
	result, err := Run(context.Background(), job)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPayrollJobSortsPaysAndReports(t *testing.T) {
	data := map[string]*DataSet{"DEMO.HOURS": records(80, "E00002045002000", "# note", "E00001040001050", "E00003ABCD01000", "E00004100010000")}
	job := library{"PAYROLL": payroll}.job(t, payrollJob, data)
	job.Aliases, job.Symbols = map[string]string{"FDSSORT": "SORT"}, map[string]string{"limit": "9999"}
	result := runJob(t, job)
	if result.Failure != "" || result.Code != 4 {
		t.Fatalf("code %d, failure %q\n%s", result.Code, result.Failure, result.Output)
	}
	out := result.Changed["DEMO.PAY.OUT"]
	// E00001: 40.0 x 10.50; E00002: (40 + 5 x 1.5) x 20.00; E00004: (40 + 60 x 1.5) x 100.00.
	want := "E00001\x00\x00\x42\x00\x0cL" + "E00002\x00\x00\x95\x00\x0cM" + "E00004\x00\x13\x00\x00\x0cH"
	if out == nil || out.Length != 12 || string(out.Data) != want {
		t.Fatalf("pay file %+v\n%s", out, result.Output)
	}
	for _, line := range []string{"PAID 0003 TOTAL 00001437000", "E00004  $13,000.00   CLASS H", "PAYJOB PAY PGM=PAYROLL RC=0004", "NOTIFY PGM=IEFBR14 was bypassed"} {
		if !strings.Contains(result.Output, line) {
			t.Errorf("the output lacks %q:\n%s", line, result.Output)
		}
	}
	if len(result.Changed) != 1 {
		t.Errorf("changed %v", result.Changed)
	}
}

const writer = `
       IDENTIFICATION DIVISION.
       PROGRAM-ID. WRITER.
       ENVIRONMENT DIVISION.
       INPUT-OUTPUT SECTION.
       FILE-CONTROL.
           SELECT OUT-FILE ASSIGN TO OUT1.
           SELECT OPTIONAL EXTRA ASSIGN TO NOTTHERE.
       DATA DIVISION.
       FILE SECTION.
       FD  OUT-FILE.
       01  OUT-RECORD             PIC X(4).
       FD  EXTRA.
       01  EXTRA-RECORD           PIC X(4).
       PROCEDURE DIVISION.
           OPEN OUTPUT OUT-FILE
           WRITE OUT-RECORD FROM "HEAD"
           CLOSE OUT-FILE
           OPEN INPUT EXTRA
           READ EXTRA AT END DISPLAY "NO EXTRA" END-READ
           OPEN EXTEND OUT-FILE
           WRITE OUT-RECORD FROM "TAIL"
           CLOSE OUT-FILE EXTRA
           GOBACK.
`

// TestStepsReadWhatTheyWroteAndKeepOtherDataSets runs one step for each way in
// which a job could lose data without a word.
func TestStepsReadWhatTheyWroteAndKeepOtherDataSets(t *testing.T) {
	for name, step := range map[string]struct {
		jcl, want string // want is each changed data set, and the code
	}{
		"extend after output": {"PGM=WRITER\n//OUT1 DD DSN=NEW,DISP=(NEW,CATLG)", "NEW=HEADTAIL RC=0"},
		"read back": {"PGM=IDCAMS\n//A DD DSN=OLD,DISP=SHR\n//B DD DSN=NEW1,DISP=(,CATLG)\n//C DD DSN=NEW2,DISP=(,CATLG)\n//SYSIN DD *\n REPRO INFILE(A) OUTFILE(B)\n REPRO INFILE(B) OUTFILE(C)",
			"NEW1=ABCDEFGH NEW2=ABCDEFGH RC=0"},
		"passed by a failed step": {"PGM=FAILS\n//OUT1 DD DSN=&&T,DISP=(NEW,PASS)\n//T EXEC PGM=IDCAMS,COND=EVEN\n//A DD DSN=&&T,DISP=(OLD,PASS)\n//B DD DSN=NEW1,DISP=(,CATLG)\n//SYSIN DD *\n REPRO INFILE(A) OUTFILE(B)", "S0CB"},
		"dummy":                   {"PGM=ICEGENER\n//SYSUT1 DD *\nX\n//SYSUT2 DD DUMMY,DSN=OLD,DISP=(OLD,DELETE)", "RC=0"},
		"concatenation":           {"PGM=IEFBR14\n//A DD DSN=MORE,DISP=SHR\n// DD DSN=OLD,DISP=(OLD,DELETE)", "OLD deleted RC=0"},
		"deleted in the step":     {"PGM=IDCAMS\n//A DD DSN=OLD,DISP=OLD\n//SYSIN DD *\n DELETE OLD", "OLD deleted RC=0"},
		"last code":               {"PGM=IDCAMS\n//SYSIN DD *\n SET LASTCC = 99\n DELETE OLD", "RC=16"},
		"DO":                      {"PGM=IDCAMS\n//SYSIN DD *\n DELETE MORE\n IF LASTCC > 0 THEN DO\n DELETE OLD\n END", "THEN DO"},
		"THEN without hyphen":     {"PGM=IDCAMS\n//SYSIN DD *\n DELETE X\n IF LASTCC = 0 THEN\n DELETE OLD", "after a hyphen"},
		"ELSE":                    {"PGM=IDCAMS\n//SYSIN DD *\n IF LASTCC > 0 THEN SET MAXCC = 0 ELSE SET MAXCC = 12", "ELSE SET"},
		"unknown word":            {"PGM=IDCAMS\n//SYSIN DD *\n DELETE OLD NOSCRATCH", "NOSCRATCH"},
		"output to two":           {"PGM=ICEGENER\n//SYSUT1 DD DSN=MORE,DISP=SHR\n//SYSUT2 DD DSN=OLD,DISP=OLD\n// DD DSN=OLD,DISP=OLD", "only read"},
		"name of another step":    {"PGM=IDCAMS\n//S.SYSIN DD *\n DELETE OLD", "not a statement name"},
		"constant of 1 MB":        {"PGM=SORT\n//SORTIN DD DSN=OLD,DISP=SHR\n//SORTOUT DD SYSOUT=*\n//SYSIN DD *\n OPTION COPY\n INCLUDE COND=(1,1,ZD,EQ,0x1p9999999)", "does not fit the format"},
		"dummy in a series":       {"PGM=IEFBR14\n//A DD DSN=MORE,DISP=SHR\n// DD DUMMY", "DUMMY in a concatenation"},
		"in-stream and DSN":       {"PGM=ICEGENER\n//SYSUT2 DD SYSOUT=*\n//SYSUT1 DD *,DSN=&&INP\nX", "only one of"},
		"in-stream and DUMMY":     {"PGM=ICEGENER\n//SYSUT2 DD SYSOUT=*\n//SYSUT1 DD *,DUMMY\nX", "only one of"},
		"SYSOUT and DSN":          {"PGM=IEFBR14\n//A DD SYSOUT=*,DSN=OLD", "only one of"},
		"in-stream of 100":        {"PGM=IEFBR14\n//A DD *,LRECL=100\nX", "80 bytes, not 100"},
		"SYSOUT to a writer":      {"PGM=IEFBR14\n//A DD SYSOUT=(A,INTRDR)", "(A,INTRDR)"},
		"SORT after END":          {"PGM=SORT\n//SORTIN DD DSN=OLD,DISP=SHR\n//SORTOUT DD SYSOUT=(A)\n//SYSIN DD *\n OPTION COPY\n END\n OMIT COND=(1,1,CH,EQ,C'A')", "behind END"},
		"SORT with RECORD":        {"PGM=SORT\n//SORTIN DD DSN=OLD,DISP=SHR\n//SORTOUT DD SYSOUT=*\n//SYSIN DD *\n OPTION COPY\n RECORD TYPE=V", "RECORD TYPE=V"},
	} {
		fails := strings.Replace(strings.Replace(writer, "PROCEDURE DIVISION.", "WORKING-STORAGE SECTION.\n       01  N PIC 9 VALUE 1.\n       PROCEDURE DIVISION.", 1), "GOBACK", "DIVIDE 0 INTO N", 1)
		data := map[string]*DataSet{"OLD": records(4, "ABCD", "EFGH"), "MORE": records(4, "IJKL")}
		result := runJob(t, library{"WRITER": writer, "FAILS": fails}.job(t, "//J JOB\n//S EXEC "+step.jcl+"\n", data))
		got := ""
		for _, name := range []string{"MORE", "NEW", "NEW1", "NEW2", "OLD"} {
			if changed, ok := result.Changed[name]; ok && changed == nil {
				got += name + " deleted "
			} else if ok {
				got += name + "=" + string(changed.Data) + " "
			}
		}
		if got += fmt.Sprintf("RC=%d", result.Code); result.Failure != "" {
			got = result.Failure
			if len(result.Changed) > 0 {
				t.Errorf("%s failed and changed %v", name, result.Changed)
			}
		}
		if got != step.want && (result.Failure == "" || !strings.Contains(got, step.want)) {
			t.Errorf("%s: %s, want %s\n%s", name, got, step.want, result.Output)
		}
	}
}

// TestOneBudgetBoundsWhatAJobTakes hands over what would exhaust a small host
// if any of it were not counted.
func TestOneBudgetBoundsWhatAJobTakes(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(10)) // to measure what is in use, and not what waits for the collector
	repeat := func(n int, format string) string {
		var out strings.Builder
		for i := range n {
			fmt.Fprintf(&out, format+"\n", i)
		}
		return out.String()
	}
	words := "       IDENTIFICATION DIVISION.\n       PROGRAM-ID. T.\n       DATA DIVISION.\n       WORKING-STORAGE SECTION.\n       01 A PIC X.\n       PROCEDURE DIVISION.\n" +
		strings.Repeat("           DISPLAY"+strings.Repeat(" A", 25)+"\n", 1800) + "           .\n"
	// The symbols C and G stand for more than 200 bytes.
	symbols := "// SET A='" + strings.Repeat(",", 40) + "',B='RC=0|RC=0|'\n// SET C='" + strings.Repeat("&A", 6) + "',G='" + strings.Repeat("&B", 21) + "'\n"
	for name, heavy := range map[string]struct{ programs, jcl, want string }{
		"many data sets":      {"", "PGM=IEFBR14\n" + repeat(100, "//A%d DD DSN=X%[1]d,DISP=SHR"), "S878"},
		"many names of one":   {"", "PGM=IEFBR14\n" + repeat(3000, "//A%d DD DSN=X,DISP=SHR"), ""},
		"one long series":     {"", "PGM=ICEGENER\n//SYSUT2 DD SYSOUT=*\n//SYSUT1 DD DSN=X,DISP=SHR\n" + strings.Repeat("// DD DSN=X,DISP=SHR\n", 9000), "S722"},
		"sort of bytes":       {"", "PGM=SORT\n//SORTIN DD DSN=X,DISP=SHR\n//SORTOUT DD SYSOUT=*\n//SYSIN DD *\n SORT FIELDS=(1,1,CH,A)", "S878"},
		"endless statement":   {"", "PGM=IDCAMS\n//SYSIN DD DSN=X,DISP=SHR", "S878"},
		"many sort controls":  {"", "PGM=SORT\n//SORTIN DD DSN=X,DISP=SHR\n//SORTOUT DD DUMMY\n//SYSIN DD *\n OPTION COPY\n INCLUDE COND=(" + strings.Repeat("1,1,ZD,EQ,1,OR,1,1,ZD,EQ,2,OR,1,1,ZD,EQ,3,OR,\n", 2500) + "1,1,ZD,EQ,4)", "S0C7"},
		"one line of symbols": {"", "PGM=IEFBR14\n" + symbols + "//D DD DSN=X" + strings.Repeat(",\n// "+strings.Repeat("&C", 30), 30), "longer than 16384 bytes with"},
		"many comparisons":    {"", "PGM=IEFBR14\n" + symbols + repeat(99, strings.Repeat("// IF "+strings.Repeat("&G", 27)+"&G.RC=0 THEN\n", 15)+"//T%d EXEC PGM=IEFBR14\n"+strings.Repeat("// ENDIF\n", 15)), "S878"},
		"many words":          {words, "PGM=T", ""},
		"too many words":      {words + words, "", "more than 50000 words"},
	} {
		x := bytes.Repeat([]byte("-"), MaxDataSet)
		job := Job{JCL: "//J JOB\n//S EXEC " + heavy.jcl + "\n", Programs: NewLibrary(map[string]string{"T": heavy.programs}, nil),
			Load: func(string) (*DataSet, error) { return &DataSet{Length: 1, Data: bytes.Clone(x)}, nil }}
		runtime.GC()
		var now runtime.MemStats
		runtime.ReadMemStats(&now)
		before, most, done, stopped := now.HeapAlloc, uint64(0), make(chan bool), make(chan bool)
		go func() {
			defer close(stopped)
			for {
				select {
				case <-done:
					return
				case <-time.After(time.Millisecond):
					var now runtime.MemStats
					runtime.ReadMemStats(&now)
					most = max(most, now.HeapAlloc)
				}
			}
		}()
		began := time.Now()
		failure := ""
		if heavy.programs != "" {
			if err := NewLibrary(map[string]string{"T": heavy.programs}, nil).Check(t.Context()); err != nil {
				failure = err.Error()
			}
		}
		if heavy.jcl != "" && failure == "" {
			failure = runJob(t, job).Failure
		}
		took := time.Since(began)
		close(done)
		<-stopped
		used := int64(max(most, before)-before) >> 20
		t.Logf("%s: %d MiB, %v, %.200s", name, used, took, failure)
		if used > 64 || (failure == "") != (heavy.want == "") || !strings.Contains(failure, heavy.want) {
			t.Errorf("%s took %d MiB and ended with %q, want %q", name, used, failure, heavy.want)
		}
	}
}
