package v1alpha1

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
)

// The generator needs the group as a literal marker; Group is the one constant in Go. They must agree.
func TestGroupMarkerEqualsConstant(t *testing.T) {
	src, err := os.ReadFile("groupversion_info.go")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^// \+groupName=(\S+)$`).FindSubmatch(src)
	if m == nil {
		t.Fatal("groupversion_info.go has no +groupName marker")
	}
	if string(m[1]) != Group {
		t.Fatalf("marker %q, constant %q", m[1], Group)
	}
	if n := len(regexp.MustCompile(`"matrix\.`).FindAll(src, -1)); n != 1 {
		t.Fatalf("the group literal is in groupversion_info.go %d times, want once (the constant)", n)
	}
}

func TestSchemeKnowsAllKinds(t *testing.T) {
	s := runtime.NewScheme()
	if err := AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"MatrixConnector", "MatrixConnectorList", "MatrixRoom", "MatrixRoomList", "MatrixAccessRule", "MatrixAccessRuleList"} {
		if !s.Recognizes(GroupVersion.WithKind(kind)) {
			t.Errorf("%s is not registered", kind)
		}
	}
}

func TestGroupVersion(t *testing.T) {
	if GroupVersion.String() != Group+"/v1alpha1" {
		t.Fatalf("got %s", GroupVersion)
	}
}

// The generated CRDs carry the group of the constant, and the deepcopy code is there.
func TestGeneratedFilesAgreeWithGroup(t *testing.T) {
	dir := "../../charts/any-agents-matrix-connector-crds/templates"
	for _, plural := range []string{"matrixconnectors", "matrixrooms", "matrixaccessrules"} {
		b, err := os.ReadFile(filepath.Join(dir, Group+"_"+plural+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"\n  group: " + Group + "\n", "\n  name: " + plural + "." + Group + "\n", "name: v1alpha1\n"} {
			if !strings.Contains(string(b), want) {
				t.Errorf("%s does not contain %q", plural, want)
			}
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil || len(files) != 3 {
		t.Errorf("want three files in %s, got %v (%v)", dir, files, err)
	}
	if _, err := os.Stat("zz_generated.deepcopy.go"); err != nil {
		t.Error(err)
	}
}
