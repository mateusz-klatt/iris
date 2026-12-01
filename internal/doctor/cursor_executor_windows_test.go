package doctor

import (
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/integrate"
)

func TestDoctorGradesWindowsCursorExecutorApartFromItsCanary(t *testing.T) {
	t.Setenv("IRIS_FAKE_STDOUT", "{}")
	t.Setenv("IRIS_FAKE_EXIT", "0")
	t.Setenv("IRIS_FAKE_NO_RECEIPT", "0")
	layout := doctorLayout(t)
	lookup := layout.LookPath
	iris := layout.Iris()
	layout.LookPath = func(name string) (string, error) {
		if name == "cursor-agent" {
			return iris, nil
		}
		return lookup(name)
	}
	cursor, _ := integrate.ByName(integrate.Cursor)
	if err := cursor.Install(layout, nil); err != nil {
		t.Fatal(err)
	}
	if row := doctorRow(t, layout, integrate.Cursor); row.Status != StatusOK || row.Detail != cursorBashNotObserved {
		t.Fatalf("the installed hook should pass the canary without a Bash hint: %+v", row)
	}
	layout.Getenv = func(name string) string {
		if name == "SHELL" {
			return `C:\Program Files\Git\bin\bash.exe`
		}
		return ""
	}
	row := doctorRow(t, layout, integrate.Cursor)
	if row.Status != StatusSilent || row.readinessStatus != StatusOK || !strings.Contains(row.Detail, "SHELL points at Bash") {
		t.Fatalf("the Bash hint should lower the grade without invalidating the canary: %+v", row)
	}
}
