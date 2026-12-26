package mainframe

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const checkedData = `01 N PIC 9(3) VALUE 7.
01 S PIC S9(3) VALUE -7.
01 D PIC 9V9 VALUE 1.5.
01 T PIC X(10) VALUE "HELLO".
01 E PIC ZZ9.9.
01 P PIC 9(3) COMP-3 VALUE 5.
01 B PIC S9(4) COMP VALUE 3.
01 L PIC S9(3) SIGN LEADING SEPARATE.
01 TR PIC S9(3) SIGN IS TRAILING SEPARATE CHARACTER.
01 G.
05 V PIC 9 OCCURS 3 INDEXED BY VX VALUE 5.
05 W PIC X(4) VALUE "LEFT".
05 FILLER PIC X.
01 H. 05 W PIC X(4) VALUE "BACK".
01 F PIC X VALUE "N". 88 YES VALUE "Y".
01 F2 PIC X VALUE "N". 88 TWICE VALUE "Y". 88 TWICE VALUE "N".`

// Statements that the interpreter cannot run as COBOL defines them are refused
// before the job starts, with the place and the reason.
func TestCOBOLStatementsThatAreNotRunAreRefused(t *testing.T) {
	for statements, want := range map[string]string{
		`ADD 1 TO T`: "A number is expected here",
		`ADD 1 TO`:   "A name is expected",
		`DIVIDE 7 BY 2 GIVING N ROUNDED REMAINDER S`:               "REMAINDER with ROUNDED",
		`DIVIDE 7 BY 2 GIVING N S REMAINDER P`:                     "REMAINDER with ROUNDED",
		`DIVIDE 7 BY 2 GIVING N REMAINDER T`:                       "T is not a number",
		`ADD 1 TO N ON SIZE ERROR END-ADD`:                         "A statement is expected",
		`STRING D DELIMITED BY SIZE INTO T`:                        "Text is expected here",
		`STRING "A" DELIMITED BY SIZE INTO N`:                      "STRING needs text operands",
		`UNSTRING T DELIMITED BY "," INTO E`:                       "UNSTRING cannot fill the edited item",
		`UNSTRING T DELIMITED BY "," INTO W OF G DELIMITER IN F`:   "DELIMITER IN or COUNT IN",
		`UNSTRING T DELIMITED BY "," INTO F WITH POINTER N`:        "this form of UNSTRING",
		`INSPECT P TALLYING N FOR ALL "A"`:                         "INSPECT needs an item of characters",
		`INSPECT T TALLYING N FOR ALL "L" BEFORE "O"`:              "INSPECT with BEFORE or AFTER",
		`INSPECT T TALLYING N FOR ALL "L" ALL "E"`:                 "INSPECT with several phrases",
		`INSPECT T REPLACING CHARACTERS BY "X"`:                    "INSPECT REPLACING CHARACTERS",
		`INSPECT T REPLACING ALL "L" BY "X" ALL "E" BY "Y"`:        "INSPECT with several phrases",
		`IF N DISPLAY "X" END-IF`:                                  "A comparison is expected",
		`IF NO-SUCH DISPLAY "X" END-IF`:                            "NO-SUCH",
		`IF YES OF F DISPLAY "X" END-IF`:                           "qualified condition-names",
		`IF TWICE DISPLAY "X" END-IF`:                              "qualified condition-names",
		`IF 5 IS NUMERIC DISPLAY "X" END-IF`:                       "NUMERIC tests a data item",
		`IF N IS ALPHABETIC DISPLAY "X" END-IF`:                    "ALPHABETIC tests a text item",
		`IF T IS POSITIVE DISPLAY "X" END-IF`:                      "POSITIVE tests a number",
		`IF T = D DISPLAY "X" END-IF`:                              "Only a whole number can be compared with text",
		`IF N = 1 END-IF`:                                          "A statement is expected",
		`IF N = 1 DISPLAY "X" PARAGRAPH`:                           "PARAGRAPH",
		`EVALUATE N ALSO S WHEN 1 ALSO 2 DISPLAY "X" END-EVALUATE`: "EVALUATE with ALSO",
		`EVALUATE N WHEN 1 ALSO 2 DISPLAY "X" END-EVALUATE`:        "EVALUATE with ALSO",
		`EVALUATE N WHEN 1 END-EVALUATE`:                           "A statement is expected",
		`EVALUATE N END-EVALUATE`:                                  "WHEN is expected",
		`PERFORM VARYING N FROM 1 BY 1 UNTIL N > 2 AFTER S FROM 1 BY 1 UNTIL S > 2 CONTINUE END-PERFORM`: "PERFORM VARYING with AFTER",
		`PERFORM D TIMES CONTINUE END-PERFORM`:     "PERFORM needs a whole number",
		`PERFORM NOWHERE`:                          "NOWHERE",
		`GO TO MAIN-LINE DEPENDING ON N`:           "GO TO with DEPENDING ON",
		`MOVE E TO N`:                              "does not move the edited item",
		`MOVE V TO N`:                              "needs a subscript",
		`MOVE W TO T`:                              "qualify it with OF",
		`MOVE W OF T TO T`:                         "W",
		`MOVE ALL 5 TO T`:                          "ALL needs a text literal",
		`MOVE "" TO T`:                             "at least one character",
		`INITIALIZE G REPLACING NUMERIC DATA BY 1`: "this form of INITIALIZE",
		`SET N AT 1`:                               "TO, UP or DOWN is expected",
		`DISPLAY UPON CONSOLE`:                     "Something to display is expected",
		`ACCEPT N FROM DAY`:                        "ACCEPT FROM",
		`OPEN N`:                                   "INPUT, OUTPUT or EXTEND is expected",
		`OPEN INPUT N`:                             "N is not a file",
		`WRITE G`:                                  "G is not a record of a file",
		`MULTIPLY T BY N`:                          "A number is expected here",
		`DISPLAY "OPEN`:                            "no closing quote",
		`DISPLAY X"4"`:                             "is not a hexadecimal literal",
		`DISPLAY # N`:                              "is not COBOL",
		`COPY NOTHERE.`:                            "no COPY member NOTHERE",
		`COPY PART REPLACING A BY B.`:              "COPY member. without other phrases",
		`COPY LOOP.`:                               "nested more than 5 deep",
		`COMPUTE N = ` + strings.Repeat("( ", 120) + "1": "nested too deeply",
	} {
		copies := library{"LOOP": "           COPY LOOP.\n", "PART": "           DISPLAY \"PART\".\n"}
		if err := NewLibrary(library{"T": program(checkedData, statements)}, copies).Check(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", statements, err, want)
		}
	}
}

// The same holds for the divisions before the statements. Each case changes one
// line of the program writer.
func TestCOBOLDivisionsThatAreNotRunAreRefused(t *testing.T) {
	const file, record, division = "SELECT OUT-FILE ASSIGN TO OUT1.", "       01  OUT-RECORD             PIC X(4).", "       PROCEDURE DIVISION."
	for _, c := range [][3]string{
		{"IDENTIFICATION DIVISION", "SOMETHING DIVISION", "IDENTIFICATION DIVISION is expected"},
		{"INPUT-OUTPUT SECTION.", "CONFIGURATION SECTION.\n       SPECIAL-NAMES.\n       INPUT-OUTPUT SECTION.", "SPECIAL-NAMES"},
		{file, file + "\n           " + file, "selected twice"},
		{file, "SELECT OUT-FILE ASSIGN TO 5.", "ASSIGN must name a DD statement"},
		{file, "SELECT OUT-FILE ASSIGN TO TOOLONGNAME.", "not the name of a DD statement"},
		{file, "SELECT OUT-FILE ASSIGN TO OUT1 ORGANIZATION IS INDEXED.", "not SEQUENTIAL"},
		{file, "SELECT OUT-FILE ASSIGN TO OUT1 PASSWORD IS X.", "PASSWORD"},
		{file, "SELECT OUT-FILE ASSIGN TO OUT1 FILE STATUS IS EXTRA-RECORD.", "must have two characters"},
		{"       DATA DIVISION.", "       I-O-CONTROL.\n       DATA DIVISION.", "I-O-CONTROL"},
		{"       FD  OUT-FILE.", "       SD  OUT-FILE.", "sort files"},
		{"       FD  OUT-FILE.", "       FD  NO-FILE.", "NO-FILE has no SELECT entry"},
		{"       FD  EXTRA.\n       01  EXTRA-RECORD           PIC X(4).\n", "", "EXTRA has no FD entry"},
		{"FD  OUT-FILE.", "FD  OUT-FILE RECORDING MODE IS V.", "RECORDING MODE that is not F"},
		{"FD  OUT-FILE.", "FD  OUT-FILE RECORD CONTAINS 1 TO 4 CHARACTERS.", "variable length"},
		{"FD  OUT-FILE.", "FD  OUT-FILE LINAGE 5.", "LINAGE"},
		{record + "\n", "", "OUT-FILE has no record description"},
		{record, "       01  OUT-RECORD             PIC X(40000).", "The records of OUT-FILE are longer"},
		{division, "       LOCAL-STORAGE SECTION.\n" + division, "LOCAL-STORAGE SECTION"},
		{division, "       WORKING-STORAGE SECTION.\n       01  A PIC X(900000).\n       01  B PIC X(900000).\n" + division, "bytes"},
		{division, "       OTHER DIVISION.", "PROCEDURE DIVISION is expected"},
		{division, "       LINKAGE SECTION.\n       01  L PIC X.\n       PROCEDURE DIVISION USING L.", "The USING item must be"},
		{division, "       LINKAGE SECTION.\n       01  L PIC X.\n" + division, "not in PROCEDURE DIVISION USING"},
		{division, "       LINKAGE SECTION.\n       01  L. 05 N PIC S9(4) COMP. 05 X PIC X.\n       01  M PIC X.\n       PROCEDURE DIVISION USING L M.", "more than one USING item"},
		{division, division + "\n       DECLARATIVES.", "DECLARATIVES"},
		{division, division + "\n       A SECTION.\n       B.\n           CONTINUE.\n       A SECTION.", "The section A is defined twice"},
		{division, division + "\n       B.\n           CONTINUE.\n       B.\n           CONTINUE.", "The paragraph B is defined twice"},
		{division, division + "\n       MAIN.\n           PERFORM B.\n       X SECTION.\n       B.\n           CONTINUE.\n       Y SECTION.\n       B.\n           CONTINUE.", "the name of several paragraphs"},
		{"OPEN INPUT EXTRA", "OPEN I-O EXTRA", "OPEN I-O"},
		{`WRITE OUT-RECORD FROM "HEAD"`, `WRITE OUT-RECORD FROM "HEAD" BEFORE ADVANCING 1`, "WRITE BEFORE ADVANCING"},
		{"GOBACK.", "GOBACK.\n       END PROGRAM WRITER.\n       IDENTIFICATION DIVISION.", "more than one program"},
		{"           GOBACK.", "      -    GOBACK.", "continuation lines"},
		{"           GOBACK.", "     XZ    GOBACK.", "Column 7"},
		{"           GOBACK.", "\t   GOBACK.", "has a tab"},
	} {
		text := strings.Replace(writer, c[0], c[1], 1)
		if text == writer {
			t.Fatalf("%q is not in the program", c[0])
		}
		if err := NewLibrary(library{"T": text}, nil).Check(t.Context()); err == nil || !strings.Contains(err.Error(), c[2]) {
			t.Errorf("%q: %v, want %q", c[1], err, c[2])
		}
	}
	for source, want := range map[string]string{
		"01 A PIC 9(0).":                       "is not a picture",
		"01 A PIC 9S9.":                        "not its first character",
		"01 A PIC 9V9V9.":                      "two decimal points",
		"01 A PIC 9CX.":                        "does not support PIC",
		"01 A PIC N(3).":                       "does not support PIC",
		"01 A PIC Z(200).":                     "too long for a number",
		"01 A PIC XZ.":                         "alphanumeric edited",
		"01 A PIC SZZ9.":                       "mixes S with editing",
		"01 A PIC 9(19).":                      "supports 1 to 18",
		"01 A PIC Z*9.":                        "two ways to suppress zeros",
		"01 A PIC X. 01 B REDEFINES A PIC XX.": "is larger than A",
		"01 A. 05 B PIC X. 05 C REDEFINES B PIC XX.": "is larger than B",
		"01 A.":                                           "neither a picture nor items below it",
		"88 A VALUE 1.":                                   "must follow a data item",
		"66 A PIC X.":                                     "does not support level 66",
		"05 A PIC X.":                                     "must be below a level 01",
		"01 A PIC X. 05 B PIC X.":                         "cannot have items below it",
		"01 A PIC X. 01 B REDEFINES C PIC X.":             "C cannot be redefined here",
		"01 A PIC X PIC X.":                               "One picture is expected",
		"01 A PIC S9 SIGN LEADING.":                       "SIGN without SEPARATE",
		"01 A PIC X SIGN LEADING SEPARATE.":               "SIGN needs a signed DISPLAY number",
		"01 A PIC X OCCURS 2.":                            "OCCURS at this level",
		"01 A. 05 B PIC X OCCURS 0.":                      "OCCURS must be 1 or more",
		"01 A. 05 B PIC X OCCURS 1 TO 3.":                 "tables of variable length",
		"01 A. 05 B PIC X OCCURS 3 ASCENDING KEY IS B.":   "keys of a table",
		"01 A PIC X. 01 B REDEFINES A PIC X VALUE \"A\".": "cannot have a VALUE",
		"01 A PIC X JUSTIFIED RIGHT.":                     "JUSTIFIED",
		"01 A PIC X. 88 B VALUE.":                         "A value is expected",
		"01 A PIC X VALUE B.":                             "A literal is expected",
		"01 A PIC":                                        "PIC must have its picture",
		"01 A. 05 B PIC X OCCURS X.":                      "A whole number is expected",
	} {
		if err := NewLibrary(library{"T": program(source, "CONTINUE")}, nil).Check(t.Context()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", source, err, want)
		}
	}
}

// The other forms of statements that the interpreter runs.
func TestCOBOLStatementsTakeTheirOtherForms(t *testing.T) {
	for statements, want := range map[string]string{
		`SUBTRACT 2 FROM N GIVING S DISPLAY S`:                                                                                    "005",
		`MULTIPLY N BY 3 GIVING S DISPLAY S`:                                                                                      "021",
		`COMPUTE N = + 4 DISPLAY N`:                                                                                               "004",
		`MOVE 4 TO N STRING "XY" DELIMITED BY SIZE INTO T WITH POINTER N DISPLAY T N`:                                             "HELXY     006",
		`MOVE 0 TO N STRING "XY" DELIMITED BY SIZE INTO T POINTER N ON OVERFLOW DISPLAY "FULL" END-STRING`:                        "FULL",
		`STRING "LONGER THAN THE ITEM" DELIMITED BY SIZE INTO T ON OVERFLOW DISPLAY T END-STRING`:                                 "LONGER THA",
		`MOVE "1,,0000003" TO T UNSTRING T DELIMITED BY "," INTO F N P NOT ON OVERFLOW DISPLAY F N P END-UNSTRING`:                "1000003",
		`INSPECT T TALLYING N FOR CHARACTERS DISPLAY N`:                                                                           "017",
		`INSPECT T REPLACING FIRST "L" BY "X" DISPLAY T`:                                                                          "HEXLO",
		`INSPECT T REPLACING LEADING "E" BY "X" DISPLAY T`:                                                                        "HELLO",
		`INSPECT T CONVERTING "EL" TO "AY" DISPLAY T`:                                                                             "HAYYO",
		`IF N <> 7 OR N <= 6 OR NOT N >= 7 DISPLAY "A" ELSE DISPLAY "B" END-IF`:                                                   "B",
		`IF N = 7 AND NOT = 8 DISPLAY "A" END-IF`:                                                                                 "A",
		`IF T = "HELLO" AND "007" = N DISPLAY "A" END-IF`:                                                                         "A",
		`IF B = "0003" DISPLAY "A" END-IF`:                                                                                        "A",
		`IF T(1:1) IS ALPHABETIC AND S IS NEGATIVE AND N IS POSITIVE AND N IS NOT ZERO DISPLAY "A" END-IF`:                        "A",
		`MOVE -12 TO TR MOVE TR TO S DISPLAY TR S`:                                                                                "012-01r",
		`MOVE 12 TO L MOVE L TO N DISPLAY L N`:                                                                                    "+012012",
		"MOVE X\"41\" TO F *> a comment\nDISPLAY F":                                                                               "A",
		`DISPLAY "SAY ""HI""" ; DISPLAY 'IT''S'`:                                                                                  "SAY \"HI\"\nIT'S",
		`MOVE ALL "AB" TO T DISPLAY T`:                                                                                            "ABABABABAB",
		`MOVE W OF H TO W OF G DISPLAY G`:                                                                                         "555BACK",
		`INITIALIZE G DISPLAY "[" V(2) W OF G "]"`:                                                                                "[0    ]",
		`SET VX TO 1 SET VX UP BY 2 SET VX DOWN BY 1 MOVE 9 TO V(VX) DISPLAY G`:                                                   "595LEFT",
		`PERFORM VARYING N FROM 1 BY 1 UNTIL N > 3 IF N = 2 EXIT PERFORM CYCLE END-IF DISPLAY N END-PERFORM`:                      "001\n003",
		`PERFORM 2 TIMES DISPLAY "T" END-PERFORM`:                                                                                 "T\nT",
		"EXIT PROGRAM DISPLAY \"ON\" EXIT PARAGRAPH\nDISPLAY \"NOT REACHED\"":                                                     "ON",
		`DISPLAY "C" UPON CONSOLE`:                                                                                                "C",
		`DISPLAY "A" WITH NO ADVANCING`:                                                                                           "A",
		`ACCEPT T FROM DATE YYYYMMDD DISPLAY T ACCEPT T FROM DATE DISPLAY T ACCEPT T FROM TIME DISPLAY T`:                         "19700101\n700101\n00000000",
		`ACCEPT N ACCEPT T FROM SYSIN DISPLAY N T`:                                                                                "042SECOND",
		`EVALUATE N WHEN 1 THRU 6 DISPLAY "LOW" WHEN 7 DISPLAY "SEVEN" END-EVALUATE EVALUATE T WHEN "X" DISPLAY "X" END-EVALUATE`: "SEVEN",
		"PERFORM B OF X.\nX SECTION.\nB.\nDISPLAY \"IN X\"":                                                                       "IN X",
	} {
		if err := NewLibrary(library{"T": program(checkedData, statements)}, nil).Check(t.Context()); err != nil {
			t.Errorf("%s: %v", statements, err)
			continue
		}
		job := library{"T": program(checkedData, statements)}.job(t, "//J JOB\n//S EXEC PGM=T\n//SYSOUT DD SYSOUT=*\n//SYSIN DD *\n42\nSECOND\n", nil)
		result := runJob(t, job)
		if result.Failure != "" || !strings.Contains(result.Output, want) {
			t.Errorf("%s: %q, want %q\n%s", statements, result.Failure, want, result.Output)
		}
	}
	copies := library{"PART": "           DISPLAY \"PART\".\n"}
	if err := NewLibrary(library{"T": program(checkedData, "COPY PART.")}, copies).Check(t.Context()); err != nil {
		t.Error("a COPY member:", err)
	}
	for statements, want := range map[string]string{
		`COMPUTE N = 2 ** 999`:                       "powers from -200 to 200",
		`INSPECT T CONVERTING T TO "AB"`:             "INSPECT CONVERTING has texts",
		`INSPECT T REPLACING ALL "L" BY "XX"`:        "INSPECT REPLACING has texts",
		`ACCEPT T ACCEPT T`:                          "ACCEPT found no further record",
		`MOVE "A" TO G MOVE V(1) TO N ADD 1 TO V(1)`: "does not hold a number",
	} {
		job := library{"T": program(checkedData, statements)}.job(t, "//J JOB\n//S EXEC PGM=T\n//SYSIN DD *\nONE\n", nil)
		if result := runJob(t, job); !strings.Contains(result.Failure, want) {
			t.Errorf("%s: %q, want %q\n%s", statements, result.Failure, want, result.Output)
		}
	}
}

// steps runs JCL whose first statement is JOB, with a library that has a
// program which ends with a code, and one that ends abnormally.
func steps(t *testing.T, jcl string, data map[string]*DataSet) Result {
	t.Helper()
	fails := "MOVE LS-CODE TO N IF N = 999 DIVIDE 0 INTO N END-IF MOVE N TO RETURN-CODE"
	source := strings.Replace(program("01 N PIC 9(3) COMP.", fails), "       PROCEDURE DIVISION.", `       LINKAGE SECTION.
       01  LS-PARM.
           05  LS-LENGTH          PIC S9(4) COMP.
           05  LS-CODE            PIC 9(3).
       PROCEDURE DIVISION USING LS-PARM.`, 1)
	return runJob(t, library{"ENDS": source}.job(t, jcl, data))
}

func TestJCLThatIsNotRunIsRefused(t *testing.T) {
	const job, step = "//J JOB\n", "//J JOB\n//S EXEC PGM=IEFBR14\n"
	for jcl, want := range map[string]string{
		strings.Repeat("x", MaxSource+1): "The JCL is larger",
		"":                               "The member has no JOB statement",
		"//":                             "The member has no JOB statement",
		job:                              "The job has no EXEC statement",
		step + "// IF RC = 0 THEN":       "An IF statement has no ENDIF",
		step + "DATA":                    "neither a JCL statement nor in-stream data",
		step + strings.Repeat("// IF RC = 0 THEN\n", 16): "nested more than 15 deep",
		step + "//A DD DSN=X,":                           "ends with a comma and is not continued",
		"//S EXEC PGM=IEFBR14":                           "The first statement must be JOB",
		step + "// SET 1=2":                              "SET needs symbol=value",
		step + "// ELSE":                                 "ELSE has no IF statement",
		step + "// ENDIF":                                "ENDIF has no IF statement",
		step + "// IF RC = 0 THEN\n// ELSE\n// ELSE":     "has two ELSE statements",
		step + "// INCLUDE MEMBER=X":                     "the JCL statement INCLUDE",
		step + "//A DD DSN='X":                           "quoted string that goes on in the next line",
		step + "//A DD DSN=&NONE":                        "The JCL symbol &NONE has no value",
		step + "// SET A='" + strings.Repeat("x", 50) + "'\n// SET B='&A&A&A'\n// SET C='&B&B'\n//A DD DSN=&C": "longer than 255 characters",
		step + "//A DD DISP=(NEW":                 "Quotes or parentheses do not match",
		step + "//T EXEC PGM=IEFBR14,COND=(0,XX)": "is not (code,operator)",
		job + job:           "this is a second JOB statement",
		"// JOB":            "The JOB statement has no name",
		"//J JOB CLASS=AB":  "CLASS must be one letter or digit",
		"//J JOB COND=ONLY": "takes no EVEN or ONLY",
		"//J JOB RESTART=S": "the JOB parameter RESTART",
		job + "//S EXEC PGM=X,PARM='" + strings.Repeat("x", 40) + "&A'":                  "&A has no value",
		job + "// SET A='" + strings.Repeat("x", 50) + "'\n//S EXEC PGM=X,PARM='&A&A&A'": "PARM is longer than 100 characters",
		job + "//S EXEC MYPROC":                                    "does not run JCL procedures, such as MYPROC",
		job + "//S EXEC PGM=X,DYNAMNBR=5":                          "the EXEC parameter DYNAMNBR",
		job + "//S EXEC PGM=TOOLONGNAME":                           "names no program with PGM=",
		job + strings.Repeat("//S EXEC PGM=IEFBR14\n", maxSteps+1): "more than",
		job + "//A DD DSN=X":                                       "A DD statement must follow an EXEC statement",
		step + "//A DD":                                            "The DD statement has no parameters",
		step + "//A DD DSN=X,DCB=(RECFM=VB)":                       "RECFM F and FB, not VB",
		step + "//A DD DSN=X,LRECL=0":                              "LRECL must be a number",
		step + "//A DD DSN=X,DCB=(DSORG=PO)":                       "DSORG=PS, not PO",
		step + "//A DD DSN=X,DCB=(OPTCD=C)":                        "the DCB parameter OPTCD",
		step + "//A DD DYNAM":                                      "the DD parameter DYNAM",
		step + "//A DD DSN=LIB(MEMBER)":                            "is not a data set name",
		step + "//A DD DSN=X,AMP=AMORG":                            "the DD parameter AMP",
		step + "//A DD DSN=X,DISP=(NEW,PASS)":                      "passes only temporary data sets",
		step + "// DD DSN=X":                                       "The DD statement has no name",
		step + "//A DD DSN=X\n//A DD DSN=X":                        "two DD statements named A",
		step + "//A DD DSN=X,DISP=(OLD,KEEP,KEEP,KEEP)":            "DISP has more than three parts",
		step + "//A DD DSN=X,DISP=(OLD,THROW)":                     "as part 2 of DISP, not THROW",
		step + "// IF RC = 0":                                      "must be IF expression THEN on one line",
		step + "// IF RC = 0 OR 1 THEN":                            "IF",
		step + "// IF RC = 0 RC THEN":                              "The IF expression is not understood at RC",
		step + "// IF " + strings.Repeat("(", 51) + "RC = 0 THEN":  "nested too deeply",
		step + "// IF (RC = 0 THEN":                                "lacks a closing parenthesis",
		step + "// IF S.ABENDCC = S0C7 THEN":                       "supports RC, ABEND and step.RUN",
		step + "// IF RC ~ 0 THEN":                                 "needs RC, an operator and a number",
		step + "// IF ABEND = YES THEN":                            "compared with TRUE and FALSE",
		step + "//A DD DSN=OLD,DISP=(NEW,CATLG)":                   "exists, and DISP asks for a new one",
		step + "//A DD DSN=NONE,DISP=SHR":                          "NONE",
		step + "//A DD DSN=OLD,DISP=SHR,LRECL=5":                   "has records of 4 bytes, not 5",
		step + "//A DD DSN=OLD,DISP=SHR\n// DD DSN=WIDE,DISP=SHR":  "records of 4 and 8 bytes",
	} {
		result := steps(t, jcl, map[string]*DataSet{"OLD": records(4, "ABCD"), "WIDE": records(8, "ABCDEFGH")})
		if !strings.Contains(result.Failure, want) {
			t.Errorf("%.200s: %q, want %q", jcl, result.Failure, want)
		}
	}
	if header, err := ParseHeader(t.Context(), "//J JOB CLASS=B\n//S EXEC PGM=IEFBR14\n", nil); err != nil || header.Name != "J" {
		t.Errorf("the header is %+v, %v", header, err)
	}
	if _, err := ParseHeader(t.Context(), "//J JOB\n", nil); err == nil {
		t.Error("a job without steps has a header")
	}
	if !IsUtility("IDCAMS") || IsUtility("ENDS") {
		t.Error("the names of the utilities are wrong")
	}
}

// Steps run or are bypassed by the codes and the ends of the steps before them.
func TestJCLConditionsChooseTheSteps(t *testing.T) {
	const ends = "//J JOB\n//A EXEC PGM=ENDS,PARM='004'\n//B EXEC PGM=ENDS,PARM=(008)\n"
	const abends = "//J JOB\n//A EXEC PGM=ENDS,PARM='004'\n//B EXEC PGM=ENDS,PARM='999'\n"
	for _, c := range []struct {
		jcl, condition string
		run            bool
	}{
		{ends, "COND=(4,LT)", false}, {ends, "COND=(4,LT,A)", true}, {ends, "COND=((8,LE,A),(4,EQ,B))", true},
		{ends, "COND=ONLY", false}, {ends, "COND=EVEN", true}, {ends, "COND=((8,EQ,B),EVEN)", false}, {abends, "COND=ONLY", true}, {abends, "COND=(0,NE)", false},
		{ends, "RC = 8", true}, {ends, "A.RC = 8", false}, {ends, "A.RC >= 4 & B.RC < 9", true}, {ends, "A.RC GT 4 OR B.RC NE 8", false}, {ends, "A.RC <= 3 | B.RC EQ 8", true},
		{ends, "NOT (A.RC = 4)", false}, {ends, "¬ RC > 8", true}, {ends, "ABEND", false}, {ends, "ABEND = FALSE", true}, {ends, "A.RUN", true}, {ends, "NONE.RUN = TRUE", false},
		{abends, "ABEND", true}, {abends, "B.ABEND EQ TRUE", true}, {abends, "A.ABEND", false},
	} {
		jcl := c.jcl + "// IF " + c.condition + " THEN\n//C EXEC PGM=IEFBR14\n// ENDIF\n"
		if strings.HasPrefix(c.condition, "COND") {
			jcl = c.jcl + "//C EXEC PGM=IEFBR14," + c.condition + "\n"
		}
		result := steps(t, jcl, nil)
		if ran := strings.Contains(result.Output, "J C PGM=IEFBR14 RC=0000"); ran != c.run {
			t.Errorf("%s: the step ran: %v, want %v\n%s\n%s", c.condition, ran, c.run, result.Failure, result.Output)
		}
	}
	for jcl, want := range map[string]string{
		"//J JOB (ACCT),'A NAME',COND=(4,LT)\n//A EXEC PGM=ENDS,PARM='008'\n//C EXEC PGM=IEFBR14\n":                                                                             "J C PGM=IEFBR14 was bypassed",
		"//J JOB\n//A EXEC PGM=ENDS,PARM='008'\n// IF RC = 0 THEN\n//B EXEC PGM=IEFBR14\n// ELSE\n//C EXEC PGM=IEFBR14\n// ENDIF\n":                                             "J C PGM=IEFBR14 RC=0000",
		"//J JOB\n// EXEC PGM=IEFBR14,REGION=0M,TIME=1\n//A DD DSN=NULLFILE,DISP=SHR,UNIT=SYSDA\n//B DD UNIT=SYSDA,SPACE=(TRK,1),DCB=(BLKSIZE=80,DSORG=PS)\n//\nBEHIND THE JOB": "J IEFBR14 PGM=IEFBR14 RC=0000",
	} {
		if result := steps(t, jcl, nil); result.Failure != "" || !strings.Contains(result.Output, want) {
			t.Errorf("%s: %q\n%s", jcl, result.Failure, result.Output)
		}
	}
}

func sorted(t *testing.T, control string, length int, lines ...string) (string, string) {
	t.Helper()
	jcl := "//J JOB\n//S EXEC PGM=SORT\n//SORTIN DD DSN=IN,DISP=SHR\n//SORTOUT DD DSN=OUT,DISP=(NEW,CATLG)\n//SYSIN DD *\n" + control + "\n"
	result := steps(t, jcl, map[string]*DataSet{"IN": records(length, lines...)})
	if result.Failure != "" || result.Changed["OUT"] == nil {
		return "", result.Failure + result.Output
	}
	return string(result.Changed["OUT"].Data), ""
}

func TestSortControlStatements(t *testing.T) {
	lines := []string{"B002", "A010", "B003", "A001"}
	for control, want := range map[string]string{
		"* a comment\n\n SORT FIELDS=(1,1,CH,A,2,3,ZD,D)\n OPTION EQUALS": "A010A001B003B002",
		" SORT FIELDS=(2,3,A),FORMAT=ZD":                                  "A001B002B003A010",
		" SORT FIELDS=(1,1,CH,D)\n SUM FIELDS=NONE":                       "B002A010",
		" SORT FIELDS=(1,1,CH,A)\n SUM FIELDS=(2,3,ZD)":                   "A011B005",
		" SORT FIELDS=(1,1,BI,A)\n SUM FIELDS=(4,1,BI)":                   "A01aB00e",
		" OPTION COPY\n INCLUDE COND=(2,3,ZD,GT,2,AND,1,1,CH,EQ,C'B')":    "B003",
		" OPTION COPY\n OMIT COND=(2,1,ZD,EQ,3,1,ZD,OR,1,1,CH,EQ,C'A')":   "",
		" OPTION COPY\n INCLUDE COND=(3,1,CH,EQ,2,1,CH)":                  "B002B003A001",
	} {
		if got, failure := sorted(t, control, 4, lines...); got != want || failure != "" && want != "" {
			t.Errorf("%s: %q, want %q\n%s", control, got, want, failure)
		}
	}
	// Sums of packed numbers, and sums that do not fit, which keep both records.
	if got, failure := sorted(t, " SORT FIELDS=(1,1,CH,A)\n SUM FIELDS=(2,2,PD)", 3, "A\x01\x2c", "A\x02\x3c", "B\x99\x9c", "B\x00\x1c"); got != "A\x03\x5cB\x99\x9cB\x00\x1c" {
		t.Errorf("the packed sums are %q\n%s", got, failure)
	}
	for control, want := range map[string]string{
		" SORT FIELDS=(1,1,CH,A)\n SORT FIELDS=(1,1,CH,A)":                "is given twice",
		" INCLUDE COND=(1,1,CH,EQ,C'A')\n OMIT COND=(1,1,CH,EQ,C'A')":     "together with its opposite",
		" SORT FIELDS=(1,1,CH,A)\n SUM FIELDS=(1,1,CH)":                   "SUM needs numeric fields",
		" MERGE FIELDS=(1,1,CH,A)":                                        "does not support the sort control statement",
		"":                                                                "no SORT FIELDS= statement",
		" OPTION COPY\n SUM FIELDS=NONE":                                  "SUM needs SORT FIELDS=",
		" SORT FIELDS=(1,1,CH)":                                           "are not groups of 4 values",
		" SORT FIELDS=(1,1,CH,X)":                                         "The order must be A or D",
		" SORT FIELDS=(0,1,CH,A)":                                         "is not a position and a length",
		" SORT FIELDS=(1,1,FL,A)":                                         "supports the sort formats",
		" SORT FIELDS=(1,19,ZD,A)":                                        "at most 18 bytes",
		" OPTION COPY\n INCLUDE COND=(1,1,CH)":                            "is not understood",
		" OPTION COPY\n INCLUDE COND=(1,1,CH,LIKE,C'A')":                  "The comparison LIKE is not understood",
		" OPTION COPY\n INCLUDE COND=(1,1,ZD,EQ,1,1,CH)":                  "a numeric field with a character field",
		" OPTION COPY\n INCLUDE COND=(1,1,CH,EQ,C'A',XOR,1,1,CH,EQ,C'B')": "goes on with XOR instead of AND or OR",
		" OPTION COPY\n INCLUDE COND=(1,1,CH,EQ,9,1,CH)":                  "A sort field reaches byte 9",
		" SORT FIELDS=(1,9,CH,A)":                                         "A sort field reaches byte 9",
	} {
		if got, failure := sorted(t, control, 4, lines...); got != "" || !strings.Contains(failure, want) {
			t.Errorf("%s: %q, %q, want %q", control, got, failure, want)
		}
	}
	for step, want := range map[string]string{
		"PGM=SORT\n//SORTIN DD DSN=OLD,DISP=SHR\n//SYSIN DD *\n OPTION COPY":                                           "The step has no DD statement SORTOUT",
		"PGM=SORT\n//SORTIN DD DSN=OLD,DISP=SHR\n//SORTOUT DD DSN=X,DISP=(,CATLG),LRECL=9\n//SYSIN DD *\n OPTION COPY": "The records of SORTIN have 4 bytes and those of SORTOUT have 9",
		"PGM=IEBGENER\n//SYSUT1 DD DSN=OLD,DISP=SHR\n//SYSUT2 DD DSN=X,DISP=(,CATLG),LRECL=9\n//SYSIN DD DUMMY":        "copies without changing the length",
		"PGM=IEBGENER\n//SYSUT1 DD DSN=OLD,DISP=SHR\n//SYSUT2 DD SYSOUT=*\n//SYSIN DD *\n GENERATE MAXFLDS=1":          "without control statements only",
		"PGM=IDCAMS\n//SYSIN DD *\n DELETE TOOLONGNAME":                                                                "is not the name of a data set",
		"PGM=IDCAMS\n//SYSIN DD *\n REPRO INDATASET(OLD) OUTFILE(X)":                                                   "REPRO with INFILE and OUTFILE",
	} {
		result := steps(t, "//J JOB\n//S EXEC "+step+"\n", map[string]*DataSet{"OLD": records(4, "ABCD")})
		if !strings.Contains(result.Failure+result.Output, want) {
			t.Errorf("%s: %q, want %q\n%s", step, result.Failure, want, result.Output)
		}
	}
}

// What a data set store or the end of the simulator causes is not the job's fault.
func TestJobsEndWithTheirHost(t *testing.T) {
	broken := errors.New("the store is closed")
	job := Job{JCL: "//J JOB\n//S EXEC PGM=IEFBR14\n//A DD DSN=X,DISP=SHR\n", Programs: NewLibrary(nil, nil), Load: func(string) (*DataSet, error) { return nil, broken }}
	if _, err := Run(t.Context(), job); !errors.Is(err, broken) {
		t.Errorf("a job whose data set cannot be read ended with %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	job = library{"T": program(checkedData, "PERFORM UNTIL N = 8 CONTINUE END-PERFORM")}.job(t, "//J JOB\n//S EXEC PGM=T\n", nil)
	if result, _ := Run(ctx, job); !strings.Contains(result.Failure, "cancelled") {
		t.Errorf("a cancelled job ended with %q", result.Failure)
	}
}
