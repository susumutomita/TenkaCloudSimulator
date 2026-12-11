package catalog

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
)

// The reference probabilities were computed by the Amazon Braket default
// simulator (testdata/braket_reference.json names the version) for random
// programs over every supported gate.
func TestBraketStateVectorMatchesTheBraketDefaultSimulator(t *testing.T) {
	data, err := os.ReadFile("testdata/braket_reference.json")
	if err != nil {
		t.Fatal(err)
	}
	var reference struct {
		Cases []struct {
			Source        string    `json:"source"`
			Qubits        int       `json:"qubits"`
			Probabilities []float64 `json:"probabilities"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &reference); err != nil || len(reference.Cases) < 20 {
		t.Fatalf("reference %v", err)
	}
	gates := map[string]bool{}
	for i, c := range reference.Cases {
		circuit, err := braketParse(c.Source)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		for _, op := range circuit.ops {
			gates[op.gate] = true
		}
		got := circuit.probabilities()
		if circuit.qubits != c.Qubits || len(got) != len(c.Probabilities) {
			t.Fatalf("case %d: %d qubits, %d probabilities", i, circuit.qubits, len(got))
		}
		for k := range got {
			if math.Abs(got[k]-c.Probabilities[k]) > 1e-9 {
				t.Fatalf("case %d state %d: %v, reference %v\n%s", i, k, got[k], c.Probabilities[k], c.Source)
			}
		}
	}
	if len(gates) != len(braketGateArity) {
		t.Fatalf("the reference exercises %d of %d gates: %v", len(gates), len(braketGateArity), gates)
	}
}

func TestBraketParseAcceptsTheSupportedSubset(t *testing.T) {
	c, err := braketParse("OPENQASM 3.0;\n// comment\nqubit[2] q;\nqubit r;\nbit[3] b;\nh q[0];\nrx(-pi / 2) r;\ncnot q[0], q[1];\nphaseshift(2.5e-1 * (pi + 1)) q[1];\nb[0] = measure r;\nmeasure q[1];\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.qubits != 3 || len(c.ops) != 4 || c.ops[1].angle != -math.Pi/2 || math.Abs(c.ops[3].angle-0.25*(math.Pi+1)) > 1e-15 || len(c.measured) != 2 || c.measured[0] != 2 || c.measured[1] != 1 {
		t.Fatalf("circuit %+v", c)
	}
	c, err = braketParse("OPENQASM 3;\nqubit[2] q;\nbit[2] b;\nx q[1];\nb = measure q;")
	if err != nil || len(c.measured) != 2 {
		t.Fatalf("whole register %+v %v", c, err)
	}
	c, err = braketParse("OPENQASM 3; qubit[3] q; h q[0];")
	if err != nil || len(c.measured) != 3 || c.measured[2] != 2 {
		t.Fatalf("no measurement measures every qubit: %+v %v", c, err)
	}
	if out := c.sample(4, "seed"); len(out) != 4 || len(out[0]) != 3 {
		t.Fatalf("sample %v", out)
	}
}

func TestBraketParseRefusesWhatTheLocalSimulatorDoesNotRun(t *testing.T) {
	declared := "OPENQASM 3; qubit[2] q; bit[2] b; "
	for name, source := range map[string]string{
		"no header":             "qubit[1] q; h q[0];",
		"other version":         "OPENQASM 2.0; qubit[1] q;",
		"empty":                 "",
		"no qubits":             "OPENQASM 3; bit[1] b;",
		"no semicolon":          declared + "h q[0]",
		"block comment":         declared + "/* x */ h q[0];",
		"include":               declared + "include \"stdgates.inc\";",
		"unknown gate":          declared + "iswap q[0], q[1];",
		"custom gate":           declared + "gate g a { h a; }",
		"physical qubit":        declared + "h $0;",
		"broadcast":             declared + "h q;",
		"index out of range":    declared + "h q[2];",
		"negative index":        declared + "h q[-1];",
		"bad index":             declared + "h q[a];",
		"undeclared":            declared + "h r[0];",
		"bit as qubit":          declared + "h b[0];",
		"angle on fixed gate":   declared + "h(pi) q[0];",
		"missing angle":         declared + "rx q[0];",
		"bad angle":             declared + "rx(pi/0) q[0];",
		"angle word":            declared + "rx(theta) q[0];",
		"angle tail":            declared + "rx(pi)) q[0];",
		"open paren":            declared + "rx((pi) q[0];",
		"wrong arity":           declared + "cnot q[0];",
		"no operands":           declared + "h;",
		"same qubit twice":      declared + "cnot q[0], q[0];",
		"gate after measure":    declared + "measure q[0]; h q[1];",
		"measured twice":        declared + "measure q[0]; measure q[0];",
		"measure into qubit":    declared + "q[0] = measure q[1];",
		"measure size mismatch": "OPENQASM 3; qubit[2] q; bit[1] b; b = measure q;",
		"arrow measure":         declared + "measure q -> b;",
		"too many qubits":       "OPENQASM 3; qubit[13] q;",
		"too many in total":     "OPENQASM 3; qubit[12] q; qubit r;",
		"late qubit":            declared + "h q[0]; qubit r;",
		"duplicate register":    declared + "qubit[1] q;",
		"gate name register":    "OPENQASM 3; qubit[1] h;",
		"bad register name":     "OPENQASM 3; qubit[1] 9q;",
		"bad size":              "OPENQASM 3; qubit[0] q;",
		"classical code":        declared + "if (b[0]) x q[1];",
		"deep nesting":          declared + "rx(" + strings.Repeat("(", 70) + "1" + strings.Repeat(")", 70) + ") q[0];",
		"deep minus":            declared + "rx(" + strings.Repeat("-", 70) + "1) q[0];",
		"overflow":              declared + "rx(1e308*10) q[0];",
	} {
		if c, err := braketParse(source); err == nil {
			t.Fatalf("%s: accepted %+v", name, c)
		}
	}
	var many strings.Builder
	many.WriteString("OPENQASM 3; qubit[1] q;")
	for i := 0; i <= braketMaxOperations; i++ {
		many.WriteString("x q[0];")
	}
	if _, err := braketParse(many.String()); err == nil {
		t.Fatal("more than the gate limit was accepted")
	}
}

// The same seed always gives the same measurements; another seed gives
// others; the frequencies follow the probabilities.
func TestBraketSamplingIsSeededAndFollowsTheProbabilities(t *testing.T) {
	c, err := braketParse("OPENQASM 3; qubit[2] q; bit[2] b; h q[0]; cnot q[0], q[1]; b = measure q;")
	if err != nil {
		t.Fatal(err)
	}
	a, b, other := c.sample(2000, "task-a"), c.sample(2000, "task-a"), c.sample(2000, "task-b")
	same, differ := true, false
	ones := 0
	for i := range a {
		if a[i][0] != a[i][1] {
			t.Fatalf("a Bell state measured %v", a[i])
		}
		same = same && a[i][0] == b[i][0]
		differ = differ || a[i][0] != other[i][0]
		ones += a[i][0]
	}
	if !same || !differ || ones < 900 || ones > 1100 {
		t.Fatalf("same %v differ %v ones %d", same, differ, ones)
	}
	x, _ := braketParse("OPENQASM 3; qubit[3] q; x q[2]; measure q[2]; measure q[0];")
	for _, shot := range x.sample(50, "s") {
		if shot[0] != 1 || shot[1] != 0 {
			t.Fatalf("x on the last qubit measured %v", shot)
		}
	}
}
