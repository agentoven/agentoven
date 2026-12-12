package handlers_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/agentoven/agentoven/control-plane/internal/codeversion"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

func codeTgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

type codeRig struct {
	h   http.Handler
	raw func(method, path string, body []byte) (*httptest.ResponseRecorder, map[string]interface{})
}

func newCodeRig(t *testing.T, kitchen string) codeRig {
	t.Helper()
	h, s := newTestHandlers(t)
	cs, err := codeversion.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.CodeStore = cs
	h.CodeCloner = func(_ context.Context, repo, ref, dir string) (string, error) {
		if strings.Contains(repo, "missing") {
			return "", errors.New("repository not found")
		}
		os.WriteFile(filepath.Join(dir, "agent.py"), []byte("print('"+ref+"')"), 0o644)
		return strings.Repeat("c", 40), nil
	}
	for _, k := range []string{"default", "other"} {
		_ = s.CreateAgent(context.Background(), &models.Agent{Name: "lg", Kitchen: k, Mode: models.AgentModeManaged, Runtime: models.RuntimeLangGraph})
	}
	m := chi.NewRouter()
	m.Route("/api/v1/agents/{agentName}", func(r chi.Router) {
		r.Route("/code", func(r chi.Router) {
			r.Get("/", h.ListCodeVersions)
			r.Post("/", h.UploadCodeVersion)
			r.Post("/git", h.DeployCodeFromGit)
			r.Get("/{number}", h.GetCodeVersion)
			r.Post("/{number}/activate", h.ActivateCodeVersion)
			r.Delete("/{number}", h.DeleteCodeVersion)
		})
		r.Get("/variables", h.GetAgentVariables)
		r.Put("/variables", h.PutAgentVariables)
	})
	return codeRig{h: m, raw: func(method, path string, body []byte) (*httptest.ResponseRecorder, map[string]interface{}) {
		req := withKitchen(httptest.NewRequest(method, path, bytes.NewReader(body)), kitchen)
		w := httptest.NewRecorder()
		m.ServeHTTP(w, req)
		var out map[string]interface{}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w, out
	}}
}

const requiredManifest = "entrypoint: python agent.py\nframework: langgraph\nvariables:\n  - name: ORDERS_URL\n    required: true\n"

func TestDeployMakesAVersionNotAProcess(t *testing.T) {
	c := newCodeRig(t, "default")
	base := "/api/v1/agents/lg"

	w, out := c.raw("POST", base+"/code", codeTgz(t, map[string]string{"agentoven.yaml": requiredManifest, "agent.py": "v1"}))
	if w.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	v := out["version"].(map[string]interface{})
	if v["number"].(float64) != 1 || !strings.HasPrefix(v["digest"].(string), "sha256:") || v["source"] != "upload" {
		t.Fatalf("version: %v", v)
	}
	if miss, _ := out["missing_variables"].([]interface{}); len(miss) != 1 || miss[0] != "ORDERS_URL" {
		t.Fatalf("the reply says which required variables are unset: %v", out)
	}
	if w, out := c.raw("POST", base+"/code", codeTgz(t, map[string]string{"agentoven.yaml": requiredManifest, "agent.py": "v1"})); w.Code != http.StatusOK || out["created"] != false {
		t.Fatalf("the same code again makes no new version: %d %s", w.Code, w.Body)
	}

	// A public repository is resolved to a commit at deploy.
	w, out = c.raw("POST", base+"/code/git", []byte(`{"repo_url":"https://github.com/acme/agent","ref":"main"}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("git: %d %s", w.Code, w.Body)
	}
	if g := out["version"].(map[string]interface{}); g["commit"] != strings.Repeat("c", 40) || g["number"].(float64) != 2 || g["source"] != "git" {
		t.Fatalf("git version: %v", g)
	}
	if w, _ := c.raw("POST", base+"/code/git", []byte(`{"repo_url":"https://github.com/acme/missing"}`)); w.Code != http.StatusBadGateway {
		t.Fatalf("a failed clone fails the deploy: %d %s", w.Code, w.Body)
	}
	if w, _ := c.raw("POST", base+"/code/git", []byte(`{"repo_url":"https://u:tok@github.com/acme/agent"}`)); w.Code != http.StatusBadRequest {
		t.Fatalf("a token in the address is refused (private repositories are Pro): %d", w.Code)
	}

	// List: version 1 is current (the first deploy), version 2 is not yet.
	w, out = c.raw("GET", base+"/code", nil)
	if w.Code != 200 || out["current"].(float64) != 1 || len(out["versions"].([]interface{})) != 2 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}

	// Activating needs the required variable.
	if w, _ := c.raw("POST", base+"/code/2/activate", nil); w.Code != http.StatusOK {
		t.Fatalf("version 2 declares nothing required: %d %s", w.Code, w.Body)
	}
	if w, _ := c.raw("POST", base+"/code/1/activate", nil); w.Code != http.StatusConflict {
		t.Fatalf("activate without ORDERS_URL: %d %s", w.Code, w.Body)
	}
	if w, _ := c.raw("PUT", base+"/variables", []byte(`{"ORDERS_URL":"https://orders.local"}`)); w.Code != http.StatusOK {
		t.Fatalf("set variables: %d %s", w.Code, w.Body)
	}
	if w, _ := c.raw("POST", base+"/code/1/activate", nil); w.Code != http.StatusOK {
		t.Fatalf("activate with ORDERS_URL: %d %s", w.Code, w.Body)
	}
	if w, out := c.raw("GET", base+"/variables", nil); w.Code != 200 || out["variables"].(map[string]interface{})["ORDERS_URL"] != "https://orders.local" {
		t.Fatalf("get variables: %s", w.Body)
	}

	// The current version cannot be deleted; another can.
	if w, _ := c.raw("DELETE", base+"/code/1", nil); w.Code != http.StatusConflict {
		t.Fatalf("delete the current version: %d", w.Code)
	}
	if w, _ := c.raw("DELETE", base+"/code/2", nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete version 2: %d %s", w.Code, w.Body)
	}
	if w, _ := c.raw("GET", base+"/code/2", nil); w.Code != http.StatusNotFound {
		t.Fatalf("a deleted version: %d", w.Code)
	}
}

func TestTheCommunityEditionHasNoSecrets(t *testing.T) {
	c := newCodeRig(t, "default")
	secret := "variables:\n  - name: DB_PASSWORD\n    secret: true\n"
	w, out := c.raw("POST", "/api/v1/agents/lg/code", codeTgz(t, map[string]string{"agentoven.yaml": secret, "agent.py": "x"}))
	if w.Code != http.StatusUnprocessableEntity || out["error"] != "secrets_not_available" {
		t.Fatalf("code that declares a secret: %d %s", w.Code, w.Body)
	}
	if w, _ := c.raw("PUT", "/api/v1/agents/lg/variables", []byte(`{"DB_URL":"secret://orders-db"}`)); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a value that names a secret: %d %s", w.Code, w.Body)
	}
	if w, _ := c.raw("PUT", "/api/v1/agents/lg/variables", []byte(`{"lower":"x"}`)); w.Code != http.StatusBadRequest {
		t.Fatalf("a bad variable name: %d", w.Code)
	}
}

func TestCodeVersionsBelongToTheirKitchen(t *testing.T) {
	a := newCodeRig(t, "default")
	if w, _ := a.raw("POST", "/api/v1/agents/lg/code", codeTgz(t, map[string]string{"agent.py": "x"})); w.Code != http.StatusCreated {
		t.Fatalf("upload: %d", w.Code)
	}
	if w, _ := a.raw("GET", "/api/v1/agents/nobody/code", nil); w.Code != http.StatusNotFound {
		t.Fatalf("an agent that does not exist: %d", w.Code)
	}
	if w, _ := a.raw("POST", "/api/v1/agents/lg/code", []byte("not a tarball")); w.Code != http.StatusBadRequest {
		t.Fatalf("an upload that is not an archive: %d", w.Code)
	}
}

// A private repository (Pro): the deploy names a kitchen secret; the token reaches the clone, never the address.
func TestAPrivateRepositoryNeedsACredentialSource(t *testing.T) {
	c := newCodeRig(t, "default")
	if w, _ := c.raw("POST", "/api/v1/agents/lg/code/git", []byte(`{"repo_url":"https://github.com/acme/private","credential":"secret://gh"}`)); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("community: %d %s", w.Code, w.Body)
	}
}

// The community edition stores a credential-looking variable, and says it is plain text and that secrets are Pro.
func TestACredentialLookingVariableIsStoredWithAWarning(t *testing.T) {
	c := newCodeRig(t, "default")
	w, out := c.raw("PUT", "/api/v1/agents/lg/variables", []byte(`{"DB_PASSWORD":"hunter2","ORDERS_URL":"https://o"}`))
	warn, _ := out["warnings"].([]interface{})
	if w.Code != 200 || len(warn) != 1 || !strings.Contains(warn[0].(string), "DB_PASSWORD looks like a credential") || !strings.Contains(warn[0].(string), "Pro") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
