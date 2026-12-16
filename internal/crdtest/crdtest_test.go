package crdtest

import "testing"

// USE_EXISTING_CLUSTER in the shell must never point the tests at a real cluster: the helper
// installs and deletes the CRDs.
func TestEnvironmentNeverUsesAnExistingCluster(t *testing.T) {
	t.Setenv("USE_EXISTING_CLUSTER", "true")
	t.Setenv("KUBECONFIG", t.TempDir()+"/missing")
	e := newEnvironment()
	if e.UseExistingCluster == nil || *e.UseExistingCluster {
		t.Fatalf("UseExistingCluster = %v, want an explicit false", e.UseExistingCluster)
	}
}
