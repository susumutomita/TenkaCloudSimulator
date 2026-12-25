package mainframe

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// program wraps data entries and statements in the rest of a COBOL program.
func program(data, statements string) string {
	var out strings.Builder
	out.WriteString("       IDENTIFICATION DIVISION.\n       PROGRAM-ID. T.\n       DATA DIVISION.\n       WORKING-STORAGE SECTION.\n")
	for _, line := range strings.Split(strings.TrimSpace(data), "\n") {
		out.WriteString("       " + strings.TrimSpace(line) + "\n")
	}
	out.WriteString("       PROCEDURE DIVISION.\n       MAIN-LINE.\n")
	for _, line := range strings.Split(strings.TrimSpace(statements), "\n") {
		column, quotes := 11, 0
		out.WriteString(strings.Repeat(" ", column))
		for _, word := range strings.Fields(line) { // program text ends in column 72
			if column += len(word) + 1; column > 72 && quotes%2 == 0 {
				out.WriteString("\n           ")
				column = 12 + len(word)
			}
			quotes += strings.Count(word, `"`)
			out.WriteString(word + " ")
		}
		out.WriteString("\n")
	}
	return "       " + strings.TrimSuffix(strings.TrimSpace(out.String()), ".") + ".\n"
}

// TestCOBOLArithmeticMovesAndControlFlow runs statements whose results the
// COBOL standard fixes. Each case displays what it computed.
func TestCOBOLArithmeticMovesAndControlFlow(t *testing.T) {
	data := `01 A PIC S9(5)V99 VALUE 123.45. 01 B PIC S9(5)V99 VALUE -10. 01 N PIC 9(3) VALUE 7. 01 Q PIC 99. 01 R PIC 99.
		01 T PIC X(10) VALUE "HELLO". 01 E PIC ZZ,ZZ9.99-. 01 E2 PIC $**,**9.99. 01 E3 PIC +++9. 01 E4 PIC 99/99/99. 01 E5 PIC Z(4)9.99CR.
		01 G. 05 G1 PIC 9(2) VALUE 12. 05 G2 PIC X(3) VALUE "ABC". 05 GT PIC 9 OCCURS 3 VALUE 5.
		01 GR REDEFINES G PIC X(8). 01 P PIC S9(5) COMP-3 VALUE -42. 01 C PIC S9(4) COMP VALUE -2. 01 F PIC X VALUE "N". 88 FOUND VALUE "Y" "T".
		01 V PIC V9(4) VALUE .0125. 01 S PIC S9(3) SIGN LEADING SEPARATE. 01 AGE PIC 99. 88 TEEN VALUE 13 THRU 19.
		01 K COMP-3. 05 K1 PIC S9(5). 01 K2 USAGE COMP. 05 K3. 10 K4 PIC S9(4). 05 K5 PIC 9(5).`
	data = strings.ReplaceAll(strings.ReplaceAll(data, ". ", ".\n"), "\t", "")
	for statements, want := range map[string]string{
		`COMPUTE A = (A + 1.555) * 2 DISPLAY A`:                                                                                  "0025001",
		`COMPUTE A ROUNDED = 10 / 3 DISPLAY A`:                                                                                   "0000333",
		`COMPUTE A ROUNDED = 2 / -3 DISPLAY A`:                                                                                   "000006w",
		`COMPUTE N = 2 ** 3 ** 2 DISPLAY N`:                                                                                      "064",
		`COMPUTE A = 1 / 3 * 3 DISPLAY A`:                                                                                        "0000099",
		`DIVIDE 17 BY 5 GIVING Q REMAINDER R DISPLAY Q R`:                                                                        "0302",
		`MOVE 8 TO R DIVIDE 999 BY 1 GIVING Q REMAINDER R ON SIZE ERROR DISPLAY Q R END-DIVIDE`:                                  "0008",
		`COMPUTE N = 1.5 ** 2 * 100 DISPLAY N`:                                                                                   "225",
		`COMPUTE A ROUNDED = 100000 * (1 + V) ** 3 DISPLAY A`:                                                                    "0379707",
		`COMPUTE A = 100 * 8 ** -2 DISPLAY A MOVE 3 TO Q COMPUTE N = 1.5 ** Q * 100 DISPLAY N`:                                   "0000100\n330",
		`COMPUTE N = 0 ** 0 ON SIZE ERROR DISPLAY "UNDEFINED" END-COMPUTE`:                                                       "UNDEFINED",
		"ADD 995 TO N NOT ON SIZE ERROR DISPLAY \"FITS\" END-ADD\nDISPLAY N":                                                     "002",
		`ADD N TO 2 GIVING Q ADD 1 N TO N GIVING R DISPLAY Q R`:                                                                  "0915",
		`ADD 995 TO N DISPLAY N`:                                                                                                 "002",
		"ADD 995 TO N ON SIZE ERROR DISPLAY \"BIG \" N NOT ON SIZE ERROR\nDISPLAY N END-ADD":                                     "BIG 007",
		`DIVIDE 0 INTO N ON SIZE ERROR DISPLAY "ZERO" END-DIVIDE`:                                                                "ZERO",
		`SUBTRACT 1 2 FROM B DISPLAY B`:                                                                                          "000130p",
		`MULTIPLY N BY N DISPLAY N`:                                                                                              "049",
		`MOVE 1234.5 TO E DISPLAY E`:                                                                                             " 1,234.50",
		`MOVE -0.05 TO E DISPLAY "[" E "]"`:                                                                                      "[     0.05-]",
		`MOVE 42 TO E2 DISPLAY E2`:                                                                                               "$****42.00",
		`MOVE -7 TO E3 DISPLAY "[" E3 "]"`:                                                                                       "[  -7]",
		`MOVE 251231 TO E4 DISPLAY E4`:                                                                                           "25/12/31",
		`MOVE -3 TO E5 DISPLAY "[" E5 "]"`:                                                                                       "[    3.00CR]",
		`MOVE 00 TO T IF T = "00" DISPLAY "ZEROS" END-IF MOVE G TO N DISPLAY N 007`:                                              "ZEROS\n12A007",
		`MOVE 1 TO Q MOVE 2 TO GT(1) MOVE GT(Q) TO Q GT(Q) DISPLAY GT(2)`:                                                        "2",
		`MOVE N TO T DISPLAY "[" T "]"`:                                                                                          "[007       ]",
		`MOVE G TO T DISPLAY T MOVE "99ZZZ321" TO GR DISPLAY G1 GT(1) GT(3)`:                                                     "12ABC555\n9931",
		`DISPLAY T(2:3) MOVE "EY" TO T(2:2) DISPLAY T`:                                                                           "ELL\nHEYLO",
		`ADD C P GIVING A DISPLAY A SUBTRACT 1 FROM P DISPLAY P`:                                                                 "000440p\n0004s",
		`MOVE -5 TO S MOVE S TO C DISPLAY S C`:                                                                                   "-005000u",
		`IF N = 1 OR 7 DISPLAY "SEVEN" ELSE DISPLAY "NO" END-IF`:                                                                 "SEVEN",
		`IF NOT (N > 5 AND A < 0) DISPLAY "A" END-IF IF N NOT = 7 OR B IS NEGATIVE DISPLAY "B".`:                                 "A\nB",
		`IF N IS GREATER THAN OR EQUAL TO 7 AND T = "HELLO" DISPLAY "Y".`:                                                        "Y",
		`SET FOUND TO TRUE IF FOUND DISPLAY F. MOVE 15 TO AGE IF TEEN DISPLAY "TEEN".`:                                           "Y\nTEEN",
		`EVALUATE N WHEN 1 THRU 6 DISPLAY "LOW" WHEN 7 WHEN 8 DISPLAY "MID" WHEN OTHER DISPLAY "X".`:                             "MID",
		"PERFORM VARYING Q FROM 1 BY 2 UNTIL Q > 5 DISPLAY Q WITH NO ADVANCING\nEND-PERFORM DISPLAY \"-\" Q":                     "010305-07",
		"PERFORM WITH TEST AFTER VARYING Q FROM 1 BY 1 UNTIL Q = 3 DISPLAY Q WITH NO ADVANCING\nEND-PERFORM DISPLAY \"-\" Q":     "010203-03",
		`PERFORM 3 TIMES ADD 1 TO N IF N = 9 EXIT PERFORM END-IF END-PERFORM DISPLAY N`:                                          "009",
		"PERFORM P1 THRU P2 GO TO P3.\nP1.\nDISPLAY \"1\" GO TO P2. DISPLAY \"NEVER\".\nP2.\nDISPLAY \"2\".\nP3.\nDISPLAY \"3\"": "1\n2\n3",
		`IF N = 7 NEXT SENTENCE ELSE DISPLAY "NO". DISPLAY "ON".`:                                                                "ON",
		"STRING T DELIMITED BY \"L\" \"-\" N DELIMITED BY SIZE INTO GR DISPLAY GR":                                               "HE-00755",
		"MOVE \"AB,,CD\" TO T UNSTRING T DELIMITED BY ALL \",\" OR SPACE INTO GR F TALLYING IN N\nDISPLAY GR F N":                "AB      C009",
		`INSPECT T REPLACING ALL "L" BY "R" INSPECT T TALLYING N FOR ALL "R" DISPLAY T N`:                                        "HERRO     009",
		`INSPECT T CONVERTING "HEO" TO "heo" DISPLAY T`:                                                                          "heLLo",
		"INITIALIZE G DISPLAY \"[\" G \"]\" IF F ALPHABETIC AND G1 NUMERIC MOVE LENGTH OF G TO N.\nDISPLAY N":                    "[00   000]\n008",
		`MOVE LENGTH OF K TO N DISPLAY N MOVE LENGTH OF K2 TO N DISPLAY N`:                                                       "003\n006",
	} {
		lines := strings.ReplaceAll(statements, " DISPLAY", "\nDISPLAY")
		result := runJob(t, library{"T": program(data, lines)}.job(t, "//J JOB\n//S EXEC PGM=T\n", nil))
		got, _, _ := strings.Cut(result.Output, "J S PGM=T")
		if strings.TrimRight(got, "\n") != want || result.Failure != "" {
			t.Errorf("%s\n shows %q, want %q %s", statements, strings.TrimRight(got, "\n"), want, result.Failure)
		}
	}
}

// TestProgramsAreRefusedByNameOrEndAbnormally keeps what the subset lacks and
// what a program does wrong from looking like success.
func TestProgramsAreRefusedByNameOrEndAbnormally(t *testing.T) {
	data := "01 N PIC 9(3) VALUE 7.\n01 T PIC X(4) VALUE \"ABCD\".\n01 G. 05 V PIC 9 OCCURS 2.\n01 C PIC 9(9) COMP."
	for statements, want := range map[string]string{
		`CALL "X"`: "the statement CALL", `EXEC SQL COMMIT END-EXEC`: "the statement EXEC", `SORT F ON ASCENDING KEY N`: "the statement SORT",
		`MOVE FUNCTION CURRENT-DATE TO T`: "FUNCTION", `COMPUTE N = FUNCTION MAX(1 2)`: "intrinsic functions",
		`MOVE M TO N`: "M is not defined", `MOVE "AB" TO N`: "cannot be moved", `IF N = 1 DISPLAY "A" FOO`: "FOO is not defined",
		`PERFORM NOWHERE`: "no paragraph or section NOWHERE", `MOVE CORRESPONDING G TO G`: "MOVE CORRESPONDING",
		`MOVE 1.5 TO G`: "with decimals cannot be moved", `EXIT PERFORM`: "outside of an inline PERFORM", `COMPUTE N = 4 ** 0.5`: "exponents that are not whole", `MOVE 1234567890123456789 TO N`: "1 to 18 digits",
	} {
		err := NewLibrary(library{"T": program(data, statements)}, nil).Check(t.Context())
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "T line ") {
			t.Errorf("%s: %v, want %q", statements, err, want)
		}
	}
	for source, want := range map[string]string{
		"01 N PIC S9(4) COMP-5.":                                "COMP-5",
		"01 K COMP-3. 05 K1 PIC S9(5) COMP.":                    "The USAGE of K1",
		"01 K COMP-3. 05 K1 PIC X.":                             "Only a numeric item",
		"01 N PIC 99 VALUE 123.":                                "The VALUE of N",
		"01 N PIC 99 VALUE 1.5.":                                "The VALUE of N",
		"01 N PIC 99 VALUE -1.":                                 "The VALUE of N",
		"01 E PIC Z9 VALUE \"05\".":                             "The VALUE of E",
		"01 G VALUE \"ABC\". 05 T PIC XX.":                      "The VALUE of G",
		"01 G VALUE \"AB\". 05 T PIC XX VALUE \"CD\".":          "T cannot have a VALUE",
		"01 G PIC X. 01 H REDEFINES G. 05 T PIC X VALUE \"A\".": "T cannot have a VALUE",
		"SOURCE-COMPUTER. IBM-Z WITH DEBUGGING MODE.":           "WITH DEBUGGING MODE",
	} {
		text := program(source, "CONTINUE")
		if strings.HasPrefix(source, "SOURCE") {
			text = strings.Replace(writer, "INPUT-OUTPUT SECTION.", "CONFIGURATION SECTION.\n       "+source+"\n       INPUT-OUTPUT SECTION.", 1)
		}
		if err := NewLibrary(library{"T": text}, nil).Check(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", source, err, want)
		}
	}
	for statements, want := range map[string]string{
		`DIVIDE 0 INTO N`: "ABEND S0CB", `MOVE T TO N ADD 1 TO N`: "ABEND S0C7", `MOVE 3 TO N MOVE 1 TO V(N)`: "ABEND U4038",
		`PERFORM UNTIL N = 8 CONTINUE END-PERFORM`: "ABEND S322", `PERFORM UNTIL N = 8 DISPLAY "LONG LINE OF OUTPUT" END-PERFORM`: "ABEND S722",
		`PERFORM MAIN-LINE`: "ABEND U4038", `MOVE 5000 TO RETURN-CODE`: "ABEND U4038", `COMPUTE C = 9 ** 200 ** 200`: "ABEND U4038",
	} {
		job := library{"T": program(data, statements)}.job(t, "//J JOB\n//S EXEC PGM=T\n//N EXEC PGM=IEFBR14\n//E EXEC PGM=IEFBR14,COND=EVEN\n", nil)
		result := runJob(t, job)
		if !strings.Contains(result.Failure, want) || !strings.Contains(result.Output, "J N PGM=IEFBR14 was bypassed") || !strings.Contains(result.Output, "J E PGM=IEFBR14 RC=0000") {
			t.Errorf("%s: %q, want %s\n%.300s", statements, result.Failure, want, result.Output)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	job := library{"T": program(data, `PERFORM UNTIL N = 8 COMPUTE C = 1.000000001 ** 200 END-PERFORM`)}.job(t, "//J JOB\n//S EXEC PGM=T\n", nil)
	if result, err := Run(ctx, job); err != nil || !strings.Contains(result.Failure, "ran longer") {
		t.Errorf("a job behind its deadline ended with %q, %v", result.Failure, err)
	}
}

func FuzzCompileAndRun(f *testing.F) {
	f.Add(payroll, payrollJob)
	f.Add(program("01 A PIC 9(3).", "MOVE 1 TO A. DISPLAY A."), "//J JOB\n//S EXEC PGM=PAYROLL\n//SYSIN DD *\n SORT FIELDS=(1,2,CH,A)\n")
	f.Fuzz(func(t *testing.T, source, jcl string) {
		hung := time.AfterFunc(8*time.Second, func() { panic("the interpreter hangs") })
		defer hung.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		sources := library{"PAYROLL": source}
		if err := NewLibrary(sources, sources).Check(ctx); err != nil && strings.Contains(err.Error(), "simulator failed") {
			t.Fatal(err)
		}
		result, err := Run(ctx, Job{JCL: jcl, Programs: NewLibrary(sources, sources), Symbols: map[string]string{"LIMIT": "9"}, Load: func(name string) (*DataSet, error) {
			return records(80, "E00001040001050", fmt.Sprint(name)), nil
		}})
		if err != nil || strings.Contains(result.Failure, "simulator failed") {
			t.Fatal(err, result.Failure)
		}
	})
}
