package python

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A guest uses the directory as any other one, stays within its room and leaves
// what it wrote for the next run.
func TestFilesAreADirectoryOfTheGuestWithinTheirRoom(t *testing.T) {
	r, err := New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close(context.Background())
	files := NewFiles(64 << 10)
	for name, data := range map[string]string{
		"app/tool.py": "import helper, os, sys\nprint(helper.VALUE, sys.argv, os.getcwd(), __file__)\n", "app/helper.py": "VALUE = 'helped'\n",
		"tests/test_sum.py": "import unittest\nclass T(unittest.TestCase):\n    def test_sum(self): self.assertEqual(1 + 1, 2)\n", "old.txt": "old", "kept.txt": "kept",
	} {
		if err := files.Put(name, []byte(data)); err != nil {
			t.Fatal(name, err)
		}
	}
	for _, name := range []string{"", ".", "/x", "../x", "a//b", "a/", "kept.txt/below", "nul\x00"} {
		if err := files.Put(name, nil); !errors.Is(err, ErrFilesName) {
			t.Errorf("Put(%q) = %v", name, err)
		}
	}
	run := func(argv []string, source string) (string, int) {
		t.Helper()
		in, err := Program{Source: source, Argv: argv, Directory: "/workspace"}.Invocation()
		if err != nil {
			t.Fatal(err)
		}
		in.Files, in.Timeout = map[string]*Files{"/workspace": files}, 30*time.Second
		result, err := r.Run(context.Background(), in)
		code, ended := ExitCode(err)
		if !ended {
			t.Fatal(err, result.Logs)
		}
		return result.Logs, code
	}
	if out, code := run([]string{"app/tool.py", "one"}, ""); code != 0 || out != "helped ['app/tool.py', 'one'] /workspace /workspace/app/tool.py\n" {
		t.Errorf("a file: %d %q", code, out)
	}
	if out, code := run([]string{"-m", "unittest", "discover", "-s", "tests"}, ""); code != 0 || !strings.Contains(out, "Ran 1 test") {
		t.Errorf("a module: %d %q", code, out)
	}
	if out, code := run([]string{"missing.py"}, ""); code != 2 || !strings.Contains(out, "can't open file '/workspace/missing.py'") {
		t.Errorf("no file: %d %q", code, out)
	}
	out, code := run([]string{"-c"}, `
import errno, os, shutil, pathlib
def refused(kind, work):
    try: work()
    except OSError as error: assert error.errno == kind, error
    else: raise AssertionError("not refused")
os.makedirs("out/deep")
with open("out/deep/a.bin", "wb") as f:
    f.write(b"0123456789"); f.seek(4); f.write(b"xy"); f.seek(0, 2); f.write(b"!"); f.truncate(8)
assert open("out/deep/a.bin", "rb").read() == b"0123xy67"
with open("log.txt", "a") as f: f.write("one\n")
with open("log.txt", "a") as f: f.write("two\n")
with open("log.txt", "r+") as f: assert f.read() == "one\ntwo\n"
os.replace("out/deep/a.bin", "out/b.bin"); os.rename("out/deep", "out/moved")
assert sorted(os.listdir("out")) == ["b.bin", "moved"]
assert os.path.isdir("out/moved") and os.path.getsize("out/b.bin") == 8
refused(errno.ENOTEMPTY, lambda: os.rmdir("out"))
refused(errno.EEXIST, lambda: open("old.txt", "x"))
refused(errno.ENOTDIR, lambda: open("old.txt/below"))
refused(errno.EISDIR, lambda: open("out", "wb"))
refused(errno.EINVAL, lambda: os.rename("out", "out/moved/again"))
refused(errno.EIO, lambda: open("big", "wb").write(b"0" * 65536))
refused(errno.EIO, lambda: os.truncate("log.txt", 1 << 40))
os.unlink("old.txt"); os.unlink("big")
os.utime("log.txt", (1, 2)); assert os.stat("log.txt").st_mtime == 2
shutil.copytree("app", "copy"); shutil.rmtree("copy")
for i in range(50):
    pathlib.Path("cycle").write_bytes(b"0" * 40000); os.unlink("cycle")
held = open("held", "w+b"); os.unlink("held"); held.write(b"0" * 40000)
refused(errno.EIO, lambda: open("second", "wb", buffering=0).write(b"0" * 40000))
held.close(); os.unlink("second")
pathlib.Path("kept.txt").touch()
for i in range(3000):
    try: open("many%d" % i, "w").close()
    except OSError as error: assert error.errno == errno.EIO; break
else: raise AssertionError("too many files")
for name in os.listdir("."):
    if name.startswith("many"): os.unlink(name)
`)
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	written := []string{}
	for name, file := range files.All() {
		if file.Written {
			written = append(written, name+"="+string(file.Data))
		}
	}
	if got := strings.Join(written, ","); got != "log.txt=one\ntwo\n,out/b.bin=0123xy67" {
		t.Errorf("written %q", got)
	}
	files.Protect()
	if out, code := run([]string{"-c"}, `
import errno, os
assert open("log.txt").read() == "one\ntwo\n" and os.listdir("out/moved") == []
for change in (lambda: open("log.txt", "r+"), lambda: open("log.txt", "a"), lambda: open("log.txt", "w"), lambda: open("new", "w"), lambda: os.mkdir("new"),
               lambda: os.unlink("log.txt"), lambda: os.rmdir("out/moved"), lambda: os.rename("log.txt", "new"), lambda: os.utime("log.txt", (1, 1))):
    try: change()
    except OSError as error: assert error.errno == errno.EROFS, error
    else: raise AssertionError("changed")
`); code != 0 {
		t.Errorf("read-only: %d %s", code, out)
	}
	if _, there := files.Get("old.txt"); there {
		t.Error("a deleted file is still there")
	}
}
