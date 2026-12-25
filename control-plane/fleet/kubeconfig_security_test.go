package fleet

import "testing"

func TestSanitizeKubeconfigBlocksLoopbackAndMetadata(t *testing.T) {
	bad := []string{
		"apiVersion: v1\nclusters:\n- name: c\n  cluster:\n    server: https://127.0.0.1:6443\n",
		"apiVersion: v1\nclusters:\n- name: c\n  cluster:\n    server: https://localhost:6443\n",
		"apiVersion: v1\nclusters:\n- name: c\n  cluster:\n    server: http://169.254.169.254/latest\n",
		"apiVersion: v1\nclusters:\n- name: c\n  cluster:\n    server: http://metadata.google.internal/computeMetadata/v1\n",
		"apiVersion: v1\nclusters:\n- name: c\n  cluster:\n    server: https://0.0.0.0:6443\n",
	}
	for _, kc := range bad {
		if _, err := sanitizeKubeconfig(kc); err == nil {
			t.Errorf("expected sanitizeKubeconfig to reject %q", kc)
		}
	}
	good := "apiVersion: v1\nclusters:\n- name: c\n  cluster:\n    server: https://34.120.1.2:443\n"
	if _, err := sanitizeKubeconfig(good); err != nil {
		t.Errorf("expected valid public kubeconfig to pass, got: %v", err)
	}
}
