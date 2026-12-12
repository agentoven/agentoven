package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/agentoven/agentoven/control-plane/internal/worker"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog/log"

	"github.com/agentoven/agentoven/control-plane/internal/codeversion"
	"github.com/agentoven/agentoven/control-plane/internal/config"
	"github.com/agentoven/agentoven/control-plane/internal/executor"
	"github.com/agentoven/agentoven/control-plane/internal/store"
	"github.com/agentoven/agentoven/control-plane/pkg/middleware"
	"github.com/agentoven/agentoven/control-plane/pkg/models"
)

// Code versions of an agent (ADR-0064 part 4) and its variables (part 6).
//
//	POST   /api/v1/agents/{agentName}/code                 upload code (a tar.gz body) as a new version
//	POST   /api/v1/agents/{agentName}/code/git             {"repo_url", "ref"}: clone a public repository at deploy
//	GET    /api/v1/agents/{agentName}/code                 the versions, the current one, and runs waiting on each
//	GET    /api/v1/agents/{agentName}/code/{number}        one version
//	POST   /api/v1/agents/{agentName}/code/{number}/activate   new runs use it (refused while a required variable is unset)
//	DELETE /api/v1/agents/{agentName}/code/{number}        refused for the current version or one a run waits on
//	GET    /api/v1/agents/{agentName}/variables            the agent's variables
//	PUT    /api/v1/agents/{agentName}/variables            replace them ({"NAME": "value"})
//
// The community edition takes CLI uploads and public repositories, and plain variables only: a version that
// declares a secret variable is refused at deploy, and so is a value that names a secret.

var codeStoreOnce sync.Once

// CodeVersions is the code store (opened on first use under the data directory).
func (h *Handlers) CodeVersions() (*codeversion.Store, error) { return h.codeStore() }

func (h *Handlers) codeStore() (*codeversion.Store, error) {
	if h.CodeStore != nil {
		return h.CodeStore, nil
	}
	var err error
	codeStoreOnce.Do(func() {
		dir := config.DataDir()
		if dir == "" {
			err = errors.New("no data directory: set AGENTOVEN_DATA_DIR")
			return
		}
		var s *codeversion.Store
		if s, err = codeversion.NewStore(filepath.Join(dir, "code")); err == nil {
			h.CodeStore = s
		}
	})
	if h.CodeStore == nil && err == nil {
		err = errors.New("the code store could not be opened")
	}
	return h.CodeStore, err
}

// codeAgent loads the agent in the path, in the request's kitchen.
func (h *Handlers) codeAgent(w http.ResponseWriter, r *http.Request) (*models.Agent, *codeversion.Store, bool) {
	kitchen := middleware.GetKitchen(r.Context())
	name := chi.URLParam(r, "agentName")
	agent, err := h.Store.GetAgent(r.Context(), kitchen, name)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			respondError(w, http.StatusNotFound, err.Error())
		} else {
			respondError(w, http.StatusInternalServerError, "could not read the agent")
		}
		return nil, nil, false
	}
	if agent.Mode == models.AgentModeExternal {
		respondError(w, http.StatusBadRequest, "an external agent's code is not kept here")
		return nil, nil, false
	}
	cs, err := h.codeStore()
	if err != nil {
		respondError(w, http.StatusServiceUnavailable, err.Error())
		return nil, nil, false
	}
	return agent, cs, true
}

func (h *Handlers) UploadCodeVersion(w http.ResponseWriter, r *http.Request) {
	agent, cs, ok := h.codeAgent(w, r)
	if !ok {
		return
	}
	code, err := codeversion.ReadArchive(http.MaxBytesReader(w, r.Body, codeversion.MaxArchiveBytes+1))
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.addCodeVersion(w, r, agent, cs, code, codeversion.Version{Source: "upload", By: callerSubject(r)})
}

func (h *Handlers) DeployCodeFromGit(w http.ResponseWriter, r *http.Request) {
	agent, cs, ok := h.codeAgent(w, r)
	if !ok {
		return
	}
	var req struct {
		RepoURL string `json:"repo_url"`
		Ref     string `json:"ref"`
		// Credential names a kitchen secret holding an access token for a private repository (Pro).
		Credential string `json:"credential,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || req.RepoURL == "" {
		respondError(w, http.StatusBadRequest, `body must be {"repo_url": "https://...", "ref": "main"}`)
		return
	}
	ctx := r.Context()
	if req.Credential != "" {
		if h.CodeRepoToken == nil {
			respondError(w, http.StatusUnprocessableEntity, "private repositories are an AgentOven Pro feature; the community edition clones public repositories only")
			return
		}
		tok, err := h.CodeRepoToken(ctx, agent.Kitchen, req.Credential)
		if err != nil {
			respondError(w, http.StatusBadRequest, "the repository credential could not be read: "+err.Error())
			return
		}
		ctx = codeversion.WithToken(ctx, tok)
	}
	code, commit, err := codeversion.FromRepo(ctx, h.CodeCloner, req.RepoURL, req.Ref)
	if err != nil {
		status := http.StatusBadRequest
		if !errors.Is(err, codeversion.ErrRepo) && !errors.Is(err, codeversion.ErrTooLarge) && !errors.Is(err, codeversion.ErrEmpty) &&
			!errors.Is(err, codeversion.ErrLink) && !errors.Is(err, codeversion.ErrManifest) {
			status = http.StatusBadGateway
		}
		respondError(w, status, "the repository could not be deployed: "+err.Error())
		return
	}
	h.addCodeVersion(w, r, agent, cs, code, codeversion.Version{Source: "git", RepoURL: req.RepoURL, Ref: req.Ref, Commit: commit, By: callerSubject(r)})
}

func (h *Handlers) addCodeVersion(w http.ResponseWriter, r *http.Request, agent *models.Agent, cs *codeversion.Store, code *codeversion.Code, v codeversion.Version) {
	if codeversion.DeclaresSecret(code.Manifest) && !h.CodeSecretsAllowed {
		respondJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
			"error":   "secrets_not_available",
			"message": "this code declares a secret variable; secrets are an AgentOven Pro feature, and the community edition has plain variables only",
		})
		return
	}
	stored, created, err := cs.Add(agent.Kitchen, agent.Name, code, v)
	if err != nil {
		log.Error().Err(err).Str("agent", agent.Name).Msg("could not store a code version")
		respondError(w, http.StatusInternalServerError, "could not store the code")
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK // the same code as the latest version
	}
	// A new version of code that is resumed by replay is checked in the background: run twice against a scripted
	// model, the second run must ask what the first asked (ADR-0064 part 4.7).
	if created && h.Workers != nil && stored.Manifest.Entry != "" && worker.ReplayFramework(frameworkOf(agent, stored)) {
		go func(a models.Agent, n int) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			if _, _, err := h.Workers.CheckPauseSafety(ctx, &a, a.ResolvedConfig, n); err != nil {
				log.Warn().Err(err).Str("agent", a.Name).Int("version", n).Msg("replay check could not run")
			}
		}(*agent, stored.Number)
	}
	vars, _ := cs.Variables(agent.Kitchen, agent.Name)
	respondJSON(w, status, map[string]interface{}{
		"version": stored, "created": created,
		"missing_variables": codeversion.MissingRequired(stored.Manifest, vars),
	})
}

func frameworkOf(agent *models.Agent, v codeversion.Version) string {
	if v.Manifest.Framework != "" {
		return v.Manifest.Framework
	}
	return string(agent.Runtime)
}

type codeVersionView struct {
	codeversion.Version
	Current     bool `json:"current"`
	RunsWaiting int  `json:"runs_waiting"`
}

func (h *Handlers) ListCodeVersions(w http.ResponseWriter, r *http.Request) {
	agent, cs, ok := h.codeAgent(w, r)
	if !ok {
		return
	}
	versions, current, err := cs.List(agent.Kitchen, agent.Name)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not read the code versions")
		return
	}
	waiting := h.runsWaitingOnCode(r.Context(), agent)
	out := make([]codeVersionView, 0, len(versions))
	for _, v := range versions {
		out = append(out, codeVersionView{Version: v, Current: v.Number == current, RunsWaiting: waiting[v.Digest]})
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"versions": out, "current": current})
}

func codeNumber(w http.ResponseWriter, r *http.Request) (int, bool) {
	n, err := strconv.Atoi(chi.URLParam(r, "number"))
	if err != nil || n < 1 {
		respondError(w, http.StatusBadRequest, "a version number is 1 or more")
		return 0, false
	}
	return n, true
}

func (h *Handlers) GetCodeVersion(w http.ResponseWriter, r *http.Request) {
	agent, cs, ok := h.codeAgent(w, r)
	if !ok {
		return
	}
	n, ok := codeNumber(w, r)
	if !ok {
		return
	}
	v, err := cs.Get(agent.Kitchen, agent.Name, n)
	if errors.Is(err, codeversion.ErrNoVersion) {
		respondError(w, http.StatusNotFound, "no code version "+strconv.Itoa(n))
		return
	} else if err != nil {
		respondError(w, http.StatusInternalServerError, "could not read the code version")
		return
	}
	_, current, _ := cs.List(agent.Kitchen, agent.Name)
	respondJSON(w, http.StatusOK, codeVersionView{Version: v, Current: v.Number == current, RunsWaiting: h.runsWaitingOnCode(r.Context(), agent)[v.Digest]})
}

func (h *Handlers) ActivateCodeVersion(w http.ResponseWriter, r *http.Request) {
	agent, cs, ok := h.codeAgent(w, r)
	if !ok {
		return
	}
	n, ok := codeNumber(w, r)
	if !ok {
		return
	}
	v, err := cs.Activate(agent.Kitchen, agent.Name, n)
	switch {
	case errors.Is(err, codeversion.ErrNoVersion):
		respondError(w, http.StatusNotFound, "no code version "+strconv.Itoa(n))
	case errors.Is(err, codeversion.ErrMissingRequired):
		respondError(w, http.StatusConflict, err.Error())
	case err != nil:
		respondError(w, http.StatusInternalServerError, "could not activate the version")
	default:
		log.Info().Str("agent", agent.Name).Int("version", v.Number).Str("digest", v.Digest).Msg("Code version activated")
		respondJSON(w, http.StatusOK, map[string]interface{}{"version": v, "current": v.Number})
	}
}

func (h *Handlers) DeleteCodeVersion(w http.ResponseWriter, r *http.Request) {
	agent, cs, ok := h.codeAgent(w, r)
	if !ok {
		return
	}
	n, ok := codeNumber(w, r)
	if !ok {
		return
	}
	waiting := h.runsWaitingOnCode(r.Context(), agent)
	err := cs.Delete(agent.Kitchen, agent.Name, n, func(d string) bool { return waiting[d] > 0 })
	switch {
	case errors.Is(err, codeversion.ErrNoVersion):
		respondError(w, http.StatusNotFound, "no code version "+strconv.Itoa(n))
	case errors.Is(err, codeversion.ErrInUse):
		respondError(w, http.StatusConflict, err.Error())
	case err != nil:
		respondError(w, http.StatusInternalServerError, "could not delete the version")
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func (h *Handlers) GetAgentVariables(w http.ResponseWriter, r *http.Request) {
	agent, cs, ok := h.codeAgent(w, r)
	if !ok {
		return
	}
	vars, err := cs.Variables(agent.Kitchen, agent.Name)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not read the variables")
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"variables": vars})
}

func (h *Handlers) PutAgentVariables(w http.ResponseWriter, r *http.Request) {
	agent, cs, ok := h.codeAgent(w, r)
	if !ok {
		return
	}
	var vars map[string]string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&vars); err != nil {
		respondError(w, http.StatusBadRequest, `body must be {"NAME": "value", ...}`)
		return
	}
	switch err := cs.SetVariables(agent.Kitchen, agent.Name, vars, h.CodeSecretsAllowed); {
	case errors.Is(err, codeversion.ErrSecretVariable):
		respondError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, codeversion.ErrVariable):
		respondError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		respondError(w, http.StatusInternalServerError, "could not save the variables")
	default:
		names := make([]string, 0, len(vars))
		for k := range vars {
			names = append(names, k)
		}
		log.Info().Str("agent", agent.Name).Str("names", strings.Join(names, ",")).Msg("Agent variables set")
		out := map[string]interface{}{"variables": vars}
		if !h.CodeSecretsAllowed {
			if warn := credentialWarnings(vars); len(warn) > 0 {
				out["warnings"] = warn
			}
		}
		respondJSON(w, http.StatusOK, out)
	}
}

// runsWaitingOnCode counts the agent's unfinished runs per code version digest (their pinned spec).
func (h *Handlers) runsWaitingOnCode(ctx context.Context, agent *models.Agent) map[string]int {
	out := map[string]int{}
	if h.Executor == nil || h.Executor.Journal() == nil {
		return out
	}
	list, err := h.Executor.ListUnfinished(ctx, agent.Kitchen)
	if err != nil {
		return out
	}
	for _, s := range list {
		if s.AgentName != agent.Name {
			continue
		}
		js, err := h.Executor.RunState(ctx, agent.Kitchen, s.TraceID)
		if err != nil || js.Header.Spec == nil || js.Header.Spec.CodeVersion == "" {
			continue
		}
		if js.Status == executor.RunDone {
			continue
		}
		out[js.Header.Spec.CodeVersion]++
	}
	return out
}

var credentialName = regexp.MustCompile(`(?i)(PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|PRIVATE_?KEY|ACCESS_?KEY|CREDENTIAL|_KEY$|^KEY_)`)

// credentialWarnings names the variables that look like credentials: the community edition keeps variables in plain
// text and does not redact them, so a credential stored as one is readable by anyone who can read the server's files.
func credentialWarnings(vars map[string]string) []string {
	var out []string
	for k, v := range vars {
		if v != "" && credentialName.MatchString(k) {
			out = append(out, k+" looks like a credential. Variables are stored in plain text on the server and are not redacted from replies or traces; encrypted, versioned and redacted secrets are an AgentOven Pro feature (contact agentoven@techdwarfs.com, https://agentoven.dev/pricing).")
		}
	}
	sort.Strings(out)
	return out
}
