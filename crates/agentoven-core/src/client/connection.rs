//! Talk to agents the way an application talks to a database.
//!
//! ```rust,no_run
//! # async fn demo(key: String) -> anyhow::Result<()> {
//! let conn = agentoven_core::connect("https://agents.example.com?kitchen=finance")
//!     .api_key(key)
//!     .open()?;
//! let session = conn.agent("billing").session();
//! let mut run = session.send("Refund order 7").await?; // returns when it finishes, or pauses for a person
//! if run.paused() {
//!     for a in run.approvals().await? {
//!         println!("{} {:?}", a.title, a.tool_calls());
//!     }
//!     run.approve(Some("ok")).await?;
//! }
//! println!("{}", run.text());
//! # Ok(()) }
//! ```
//!
//! Streaming, the run's id, the two places a run can wait for a person and (where the server asks for one)
//! the electronic signature are handled here. [`ConnectionBuilder::on_approval`] answers pauses as they
//! happen and [`ConnectionBuilder::on_sign`] captures a signature. Everything else the control plane does is
//! on [`Connection::client`].

use std::collections::HashSet;
use std::sync::Arc;
use std::time::Duration;

use reqwest::Method;
use serde_json::{json, Map, Value};
use tokio::sync::Mutex;
use tokio::task::JoinHandle;
use tokio::time::Instant;

use super::pro::{failure, ApiError, SIGNING_TOKEN_HEADER};
use super::{seg, AgentOvenClient};

/// A hosted agent's tool call waits for a person for up to about four minutes with the run's request open.
const RUN_TIMEOUT: Duration = Duration::from_secs(300);
/// A handler that keeps approving a run that keeps pausing is stopped after this many decisions in one call.
const MAX_DECISIONS: usize = 50;
/// How long a stream is given to close by itself after it says the run ended.
const CLOSE_GRACE: Duration = Duration::from_secs(2);
/// A stream has no total time limit; the request carries this one so the client's own does not cut it.
const STREAM_LIMIT: Duration = Duration::from_secs(24 * 60 * 60);

type ApprovalHandler = Arc<dyn Fn(&Approval) -> Option<Decision> + Send + Sync>;
type SignHandler = Arc<dyn Fn(&SignPrompt) -> Option<String> + Send + Sync>;

/// What an approval handler decides. Returning `None` from the handler leaves it for somebody else.
#[derive(Debug, Clone)]
pub enum Decision {
    /// Let the run go on. `extend` is what a budget pause is raised by, e.g. `{"add_cost_usd": 2.0}`.
    Approve {
        comment: Option<String>,
        extend: Option<Value>,
    },
    /// Refuse. For a tool call, `reason` is what the model is told.
    Reject { reason: Option<String> },
}

impl Decision {
    pub fn approve() -> Self {
        Decision::Approve {
            comment: None,
            extend: None,
        }
    }

    pub fn reject(reason: impl Into<String>) -> Self {
        Decision::Reject {
            reason: Some(reason.into()),
        }
    }
}

/// How a signature is captured.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SignMethod {
    /// Return the password of the signer's local account from the handler (`None` declines).
    Password,
    /// Show [`SignPrompt::verification_url`] and [`SignPrompt::user_code`]: the person signs in their
    /// browser. What the handler returns is ignored.
    Device,
}

/// What the signing handler is asked for. `title` and `display` are what is being signed, as the server
/// describes it.
#[derive(Debug, Clone)]
pub struct SignPrompt {
    pub method: SignMethod,
    pub meaning: String,
    pub title: String,
    pub display: Value,
    pub approval_id: String,
    pub verification_url: String,
    pub user_code: String,
    pub expires_in: u64,
}

/// The server applies this decision only with a signature, and none could be captured.
#[derive(Debug, Clone)]
pub struct SignatureRequired {
    pub code: String,
    pub message: String,
}

impl std::fmt::Display for SignatureRequired {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}: {}", self.code, self.message)
    }
}

impl std::error::Error for SignatureRequired {}

fn unsigned(code: &str, message: &str) -> anyhow::Error {
    SignatureRequired {
        code: code.to_string(),
        message: message.to_string(),
    }
    .into()
}

/// The event stream ended before the run said how it ended. A run is never reported finished on a guess:
/// ask [`Connection::run`] with `run_id` where it stands.
#[derive(Debug, Clone)]
pub struct StreamInterrupted {
    pub run_id: String,
    pub message: String,
}

impl std::fmt::Display for StreamInterrupted {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "{}", self.message)
    }
}

impl std::error::Error for StreamInterrupted {}

/// Builds a [`Connection`]; see [`connect`].
pub struct ConnectionBuilder {
    url: String,
    kitchen: Option<String>,
    api_key: Option<String>,
    token: Option<String>,
    timeout: Option<Duration>,
    poll_interval: Duration,
    sign_in_browser: bool,
    on_approval: Option<ApprovalHandler>,
    on_sign: Option<SignHandler>,
}

/// Start a connection to a control plane. `url` may carry the kitchen (`https://host?kitchen=finance`) and
/// never a credential: URLs end up in logs. An empty `url` reads `AGENTOVEN_URL`; a missing key or kitchen is
/// read from `AGENTOVEN_API_KEY` and `AGENTOVEN_KITCHEN`.
pub fn connect(url: impl Into<String>) -> ConnectionBuilder {
    ConnectionBuilder {
        url: url.into(),
        kitchen: None,
        api_key: None,
        token: None,
        timeout: None,
        poll_interval: Duration::from_secs(1),
        sign_in_browser: false,
        on_approval: None,
        on_sign: None,
    }
}

impl ConnectionBuilder {
    pub fn kitchen(mut self, kitchen: impl Into<String>) -> Self {
        self.kitchen = Some(kitchen.into());
        self
    }

    /// A service's key. A machine credential can run agents and see what is waiting, and cannot sign.
    pub fn api_key(mut self, key: impl Into<String>) -> Self {
        self.api_key = Some(key.into());
        self
    }

    /// A signed-in person's token. Only a person can sign.
    pub fn token(mut self, token: impl Into<String>) -> Self {
        self.token = Some(token.into());
        self
    }

    pub fn timeout(mut self, timeout: Duration) -> Self {
        self.timeout = Some(timeout);
        self
    }

    pub fn poll_interval(mut self, every: Duration) -> Self {
        self.poll_interval = every;
        self
    }

    /// Have every signature made on the server's own page, so this program never handles a password.
    pub fn sign_in_browser(mut self, yes: bool) -> Self {
        self.sign_in_browser = yes;
        self
    }

    pub fn on_approval(
        mut self,
        handler: impl Fn(&Approval) -> Option<Decision> + Send + Sync + 'static,
    ) -> Self {
        self.on_approval = Some(Arc::new(handler));
        self
    }

    pub fn on_sign(
        mut self,
        handler: impl Fn(&SignPrompt) -> Option<String> + Send + Sync + 'static,
    ) -> Self {
        self.on_sign = Some(Arc::new(handler));
        self
    }

    pub fn open(self) -> anyhow::Result<Connection> {
        let raw = if self.url.is_empty() {
            std::env::var("AGENTOVEN_URL").unwrap_or_else(|_| "http://localhost:8080".into())
        } else {
            self.url.clone()
        };
        let mut parsed = url::Url::parse(&raw)
            .map_err(|_| anyhow::anyhow!("the server URL must start with http:// or https://"))?;
        anyhow::ensure!(
            matches!(parsed.scheme(), "http" | "https") && parsed.host_str().is_some(),
            "the server URL must start with http:// or https://"
        );
        anyhow::ensure!(
            parsed.username().is_empty() && parsed.password().is_none(),
            "put the credential in api_key or token, not in the URL"
        );
        let mut from_url = None;
        for (k, v) in parsed.query_pairs() {
            anyhow::ensure!(
                k == "kitchen",
                "a connection URL takes only ?kitchen=, not {k}: credentials go in api_key or token"
            );
            from_url = Some(v.into_owned());
        }
        parsed.set_query(None);
        anyhow::ensure!(
            !(self.kitchen.is_some() && from_url.is_some() && self.kitchen != from_url),
            "the URL and kitchen name different kitchens"
        );
        anyhow::ensure!(
            !(self.api_key.is_some() && self.token.is_some()),
            "pass api_key or token, not both"
        );
        let mut client = AgentOvenClient::new(parsed.as_str())?;
        if let Some(timeout) = self.timeout {
            client = client.with_timeout(timeout);
        }
        if let Some(credential) = self
            .token
            .or(self.api_key)
            .or_else(|| std::env::var("AGENTOVEN_API_KEY").ok())
        {
            client = client.with_api_key(credential);
        }
        if let Some(kitchen) = self
            .kitchen
            .or(from_url)
            .or_else(|| std::env::var("AGENTOVEN_KITCHEN").ok())
        {
            client = client.with_kitchen(kitchen);
        }
        anyhow::ensure!(
            !self.poll_interval.is_zero(),
            "poll_interval must be more than zero"
        );
        Ok(Connection(Arc::new(Inner {
            client,
            on_approval: self.on_approval,
            on_sign: self.on_sign,
            sign_in_browser: self.sign_in_browser,
            poll_interval: self.poll_interval,
            run_timeout: self.timeout.unwrap_or(RUN_TIMEOUT).max(RUN_TIMEOUT),
        })))
    }
}

struct Inner {
    client: AgentOvenClient,
    on_approval: Option<ApprovalHandler>,
    on_sign: Option<SignHandler>,
    sign_in_browser: bool,
    poll_interval: Duration,
    run_timeout: Duration,
}

/// A connection to one kitchen of one control plane. Cheap to clone.
#[derive(Clone)]
pub struct Connection(Arc<Inner>);

/// Which pending approvals to list. A recipe run has no session, so `session` matches agent runs only.
#[derive(Debug, Clone, Default)]
pub struct ApprovalFilter {
    pub run: Option<String>,
    pub session: Option<String>,
    pub agent: Option<String>,
    pub gate: Option<String>,
    pub limit: Option<u32>,
}

impl ApprovalFilter {
    pub fn run(id: impl Into<String>) -> Self {
        Self {
            run: Some(id.into()),
            ..Self::default()
        }
    }

    pub fn session(id: impl Into<String>) -> Self {
        Self {
            session: Some(id.into()),
            ..Self::default()
        }
    }

    fn path(&self) -> String {
        let mut q = url::form_urlencoded::Serializer::new(String::new());
        for (key, value) in [
            ("run_id", &self.run),
            ("session_id", &self.session),
            ("agent", &self.agent),
            ("gate", &self.gate),
        ] {
            if let Some(v) = value.as_deref().filter(|v| !v.is_empty()) {
                q.append_pair(key, v);
            }
        }
        if let Some(limit) = self.limit {
            q.append_pair("limit", &limit.to_string());
        }
        let q = q.finish();
        if q.is_empty() {
            "/api/v1/approvals/pending".to_string()
        } else {
            format!("/api/v1/approvals/pending?{q}")
        }
    }
}

impl Connection {
    /// A connection over a client that is already set up (the CLI's, from its saved profile).
    pub fn from_client(client: AgentOvenClient) -> Connection {
        Connection(Arc::new(Inner {
            client,
            on_approval: None,
            on_sign: None,
            sign_in_browser: false,
            poll_interval: Duration::from_secs(1),
            run_timeout: RUN_TIMEOUT,
        }))
    }

    /// [`Self::from_client`] with a signing handler.
    pub fn from_client_signing(
        client: AgentOvenClient,
        sign_in_browser: bool,
        on_sign: impl Fn(&SignPrompt) -> Option<String> + Send + Sync + 'static,
    ) -> Connection {
        Connection(Arc::new(Inner {
            client,
            on_approval: None,
            on_sign: Some(Arc::new(on_sign)),
            sign_in_browser,
            poll_interval: Duration::from_secs(1),
            run_timeout: RUN_TIMEOUT,
        }))
    }

    /// The full client, for everything this API does not cover.
    pub fn client(&self) -> &AgentOvenClient {
        &self.0.client
    }

    /// The agent called `name`. Nothing is sent until you run it.
    pub fn agent(&self, name: impl Into<String>) -> AgentRef {
        AgentRef {
            conn: self.clone(),
            name: name.into(),
        }
    }

    /// A run started earlier, by its id (an agent run or a recipe run): where it stands now.
    pub async fn run(&self, run_id: &str) -> anyhow::Result<Run> {
        let mut run = Run::new(self.clone(), run_id);
        run.refresh().await?;
        Ok(run)
    }

    /// What is waiting for a person, oldest first, across agent runs and recipe gates.
    pub async fn approvals(&self, filter: ApprovalFilter) -> anyhow::Result<Vec<Approval>> {
        let reply = self.get(&filter.path()).await?;
        Ok(reply["approvals"]
            .as_array()
            .map(|items| {
                items
                    .iter()
                    .map(|item| Approval::new(self.clone(), item.clone()))
                    .collect()
            })
            .unwrap_or_default())
    }

    /// Wait until something matching is waiting for a person. Returns nothing after `timeout`.
    pub async fn wait_for_approvals(
        &self,
        filter: ApprovalFilter,
        timeout: Option<Duration>,
    ) -> anyhow::Result<Vec<Approval>> {
        let deadline = timeout.map(|t| Instant::now() + t);
        loop {
            let found = self.approvals(filter.clone()).await?;
            if !found.is_empty() || deadline.is_some_and(|d| Instant::now() >= d) {
                return Ok(found);
            }
            tokio::time::sleep(self.0.poll_interval).await;
        }
    }

    async fn get(&self, path: &str) -> anyhow::Result<Value> {
        self.0.client.call_json(Method::GET, path, None, None).await
    }

    /// One request with its own time limit and headers; the JSON reply.
    async fn send(
        &self,
        path: &str,
        body: &Value,
        signing_token: Option<&str>,
        timeout: Option<Duration>,
    ) -> anyhow::Result<Value> {
        let client = &self.0.client;
        let mut request = client
            .authed_request(client.http.post(client.url(path)))
            .json(body);
        if let Some(token) = signing_token {
            request = request.header(SIGNING_TOKEN_HEADER, token);
        }
        if let Some(timeout) = timeout {
            request = request.timeout(timeout);
        }
        let response = request.send().await?;
        let status = response.status();
        let headers = response.headers().clone();
        let text = response.text().await?;
        if !status.is_success() {
            return Err(client
                .refusal("POST", path, status.as_u16(), &text, &headers)
                .await);
        }
        if text.trim().is_empty() {
            Ok(json!({}))
        } else {
            Ok(serde_json::from_str(&text)?)
        }
    }

    async fn decide(
        &self,
        approval: &Approval,
        approved: bool,
        comment: Option<&str>,
        extend: Option<&Value>,
    ) -> anyhow::Result<Run> {
        anyhow::ensure!(
            extend.is_none() || (approved && approval.gate == "budget_extension"),
            "extend goes with approving a budget pause"
        );
        let path = approval.raw["decide"]["path"].as_str().unwrap_or_default();
        anyhow::ensure!(
            path.starts_with("/api/v1/"),
            "the server did not say how this approval is decided"
        );
        let note_field = approval.raw["decide"]["note_field"]
            .as_str()
            .filter(|f| !f.is_empty())
            .unwrap_or("note");
        let mut body = Map::new();
        body.insert("approved".into(), json!(approved));
        if let Some(c) = comment.filter(|c| !c.is_empty()) {
            body.insert(note_field.into(), json!(c));
        }
        if let Some(e) = extend {
            body.insert("extend".into(), e.clone());
        }
        // What is signed is what the decision carries. A recipe gate's signature covers the gate, not the
        // comment; a paused run's covers its note and its budget extension.
        let mut payload = Map::new();
        if approval.gate != "recipe_gate" {
            for key in ["note", "extend"] {
                if let Some(v) = body.get(key) {
                    payload.insert(key.into(), v.clone());
                }
            }
        }
        let (body, payload) = (Value::Object(body), Value::Object(payload));
        let mut token = None;
        if approval.signature_required {
            token = Some(self.signature(approval, approved, &payload).await?);
        }
        let timeout = Some(self.0.run_timeout);
        let mut outcome = self.send(path, &body, token.as_deref(), timeout).await;
        let asks_to_sign = matches!(&outcome, Err(e) if e.downcast_ref::<ApiError>().is_some_and(|a| a.code == "signature_required"));
        if token.is_none() && asks_to_sign {
            token = Some(self.signature(approval, approved, &payload).await?);
            outcome = self.send(path, &body, token.as_deref(), timeout).await;
        }
        let reply = match outcome {
            Ok(reply) => reply,
            Err(e) => paused_reply(&e).ok_or(e)?,
        };
        let mut run = Run::new(self.clone(), &approval.run_id);
        run.agent = approval.agent.clone();
        run.session_id = approval.session_id.clone();
        run.kind = approval.kind.clone();
        if reply["status"] == "completed" && reply.get("response").is_some() {
            run.finish_from_reply(&reply);
            return Ok(run);
        }
        run.refresh().await?;
        // The server may not have moved the run on yet. What was just decided is not waiting any more.
        let decided = approval.key();
        run.pending.retain(|a| a.key() != decided);
        Ok(run)
    }

    async fn signature(
        &self,
        approval: &Approval,
        approved: bool,
        payload: &Value,
    ) -> anyhow::Result<String> {
        let meaning = if approved { "approved" } else { "rejected" };
        let Some(on_sign) = self.0.on_sign.clone() else {
            return Err(unsigned(
                "signature_required",
                "this server applies the decision only with a signature: set on_sign on the connection",
            ));
        };
        let request = json!({"gate": approval.gate, "record_id": approval.record_id, "meaning": meaning, "payload": payload});
        let challenge = self.0.client.signature_challenge(&request).await?;
        let subject = &challenge["subject"];
        let mut prompt = SignPrompt {
            method: SignMethod::Password,
            meaning: meaning.to_string(),
            title: subject["title"]
                .as_str()
                .unwrap_or(&approval.title)
                .to_string(),
            display: subject["display"].clone(),
            approval_id: approval.id.clone(),
            verification_url: String::new(),
            user_code: String::new(),
            expires_in: 0,
        };
        let reply = if challenge["reauth"] == "password" && !self.0.sign_in_browser {
            let Some(password) = on_sign(&prompt).filter(|p| !p.is_empty()) else {
                return Err(unsigned(
                    "signature_declined",
                    "on_sign gave no password, so nothing was signed or decided",
                ));
            };
            let mut body = request;
            body["digest"] = subject["digest"].clone();
            body["password"] = json!(password);
            self.0.client.request_signing_token(&body).await?
        } else {
            // The person signs in their browser, through their identity provider; this waits for the token.
            let start = match self
                .send("/api/v1/signatures/device", &request, None, None)
                .await
            {
                Ok(v) => v,
                Err(e)
                    if e.downcast_ref::<ApiError>()
                        .is_some_and(|a| a.status == 404 || a.status == 405) =>
                {
                    return Err(unsigned(
                        "device_signing_unavailable",
                        "this account signs through its identity provider and this server cannot capture that outside the dashboard: sign there",
                    ));
                }
                Err(e) => return Err(e),
            };
            prompt.method = SignMethod::Device;
            prompt.verification_url = text(&start, "verification_url_complete");
            if prompt.verification_url.is_empty() {
                prompt.verification_url = text(&start, "verification_url");
            }
            prompt.user_code = text(&start, "user_code");
            prompt.expires_in = start["expires_in"].as_u64().unwrap_or(0);
            on_sign(&prompt);
            let mut interval =
                Duration::from_secs_f64(start["interval"].as_f64().unwrap_or(2.0).max(0.0));
            if interval.is_zero() {
                interval = self.0.poll_interval;
            }
            let valid = if prompt.expires_in == 0 {
                600
            } else {
                prompt.expires_in
            };
            let deadline = Instant::now() + Duration::from_secs(valid);
            let poll = json!({"device_code": start["device_code"]});
            loop {
                if Instant::now() >= deadline {
                    return Err(unsigned(
                        "expired_token",
                        "nobody signed before the request expired",
                    ));
                }
                tokio::time::sleep(interval).await;
                match self
                    .send("/api/v1/signatures/device/token", &poll, None, None)
                    .await
                {
                    Ok(v) => break v,
                    Err(e) => match e.downcast_ref::<ApiError>() {
                        Some(a) if a.code == "authorization_pending" => continue,
                        Some(a) if a.code == "slow_down" => interval += Duration::from_secs(2),
                        Some(a) => return Err(unsigned(&a.code, &a.message)),
                        None => return Err(e),
                    },
                }
            }
        };
        reply["signing_token"]
            .as_str()
            .map(String::from)
            .ok_or_else(|| anyhow::anyhow!("the control plane sent no signing token"))
    }
}

fn text(v: &Value, key: &str) -> String {
    v[key].as_str().unwrap_or_default().to_string()
}

/// A run that paused at its budget or for repeating itself is answered with 402 or 409: a pause, not a failure.
fn paused_reply(e: &anyhow::Error) -> Option<Value> {
    let api = e.downcast_ref::<ApiError>()?;
    ((api.status == 402 || api.status == 409)
        && api.detail["status"] == "paused"
        && api.detail["trace_id"].is_string())
    .then(|| api.detail.clone())
}

/// What a run takes besides the message.
#[derive(Debug, Clone, Default)]
pub struct RunOptions {
    pub session_id: Option<String>,
    pub variables: Option<Value>,
    pub thinking: bool,
}

/// One agent of the connection's kitchen.
#[derive(Clone)]
pub struct AgentRef {
    conn: Connection,
    pub name: String,
}

fn run_body(message: &str, options: &RunOptions) -> anyhow::Result<Value> {
    anyhow::ensure!(!message.is_empty(), "a run needs a message");
    let mut body = json!({"message": message});
    // The conversation id is how a run's held tool calls are told apart from everybody else's.
    body["session_id"] = json!(match &options.session_id {
        Some(id) if !id.is_empty() => id.clone(),
        _ => format!("run-{}", uuid::Uuid::new_v4().simple()),
    });
    if let Some(v) = &options.variables {
        body["variables"] = v.clone();
    }
    if options.thinking {
        body["thinking_enabled"] = json!(true);
    }
    Ok(body)
}

impl AgentRef {
    /// Run the agent and return when it finishes or pauses for a person. With an approval handler on the
    /// connection, pauses are put to it and the run carries on.
    pub async fn run(&self, message: &str) -> anyhow::Result<Run> {
        self.run_with(message, RunOptions::default()).await
    }

    pub async fn run_with(&self, message: &str, options: RunOptions) -> anyhow::Result<Run> {
        let body = run_body(message, &options)?;
        let session_id = text(&body, "session_id");
        let agent = self.clone();
        let request = tokio::spawn(async move { agent.invoke_once(body).await });
        let flight = Flight {
            request,
            session_id,
            agent: self.clone(),
            handled: HashSet::new(),
        };
        let mut run = Flight::drive(Arc::new(Mutex::new(flight)), None).await?;
        if run.flight.is_none() {
            run.answer().await?;
        }
        Ok(run)
    }

    /// Run the agent and read what happens with [`RunStream::next`].
    pub async fn stream(&self, message: &str, options: RunOptions) -> anyhow::Result<RunStream> {
        RunStream::open(self.clone(), run_body(message, &options)?).await
    }

    /// A new conversation with the agent, made when it is first used.
    pub fn session(&self) -> Session {
        Session {
            agent: self.clone(),
            id: Arc::new(Mutex::new(None)),
            max_turns: None,
        }
    }

    /// The conversation called `id`, continued.
    pub fn session_by_id(&self, id: impl Into<String>) -> Session {
        Session {
            agent: self.clone(),
            id: Arc::new(Mutex::new(Some(id.into()))),
            max_turns: None,
        }
    }

    /// What this agent's runs are waiting for.
    pub async fn pending(&self) -> anyhow::Result<Vec<Approval>> {
        self.conn
            .approvals(ApprovalFilter {
                agent: Some(self.name.clone()),
                ..Default::default()
            })
            .await
    }

    fn path(&self, suffix: &str) -> String {
        format!("/api/v1/agents/{}{suffix}", seg(&self.name))
    }

    async fn invoke_once(&self, body: Value) -> anyhow::Result<Run> {
        let outcome = self
            .conn
            .send(
                &self.path("/invoke"),
                &body,
                None,
                Some(self.conn.0.run_timeout),
            )
            .await;
        let reply = match outcome {
            Ok(reply) => reply,
            Err(e) => paused_reply(&e).ok_or(e)?,
        };
        let mut run = Run::new(
            self.conn.clone(),
            reply["trace_id"].as_str().unwrap_or_default(),
        );
        run.agent = self.name.clone();
        run.session_id = reply["session_id"]
            .as_str()
            .filter(|s| !s.is_empty())
            .map(String::from)
            .unwrap_or_else(|| text(&body, "session_id"));
        if reply["status"] == "paused" {
            run.status = "paused".into();
            run.pending = self.conn.approvals(ApprovalFilter::run(&run.id)).await?;
            run.raw = reply;
        } else {
            run.finish_from_reply(&reply);
        }
        Ok(run)
    }
}

/// A run's request while it is open. It either returns (the run finished, or paused in a way the reply
/// reports), or a hosted agent's tool call is held for a person while it stays open. Then the caller gets a
/// paused run that keeps hold of the request: once someone decides, the same request returns with the answer.
struct Flight {
    request: JoinHandle<anyhow::Result<Run>>,
    session_id: String,
    agent: AgentRef,
    handled: HashSet<String>,
}

impl Flight {
    async fn drive(flight: Arc<Mutex<Flight>>, deadline: Option<Instant>) -> anyhow::Result<Run> {
        let mut f = flight.lock().await;
        let conn = f.agent.conn.clone();
        loop {
            let mut wait = conn.0.poll_interval;
            if let Some(d) = deadline {
                wait = wait.min(d.saturating_duration_since(Instant::now()));
            }
            if let Ok(joined) = tokio::time::timeout(wait, &mut f.request).await {
                return joined?;
            }
            // Looking is best effort; the request itself still says how the run ends. A pause the request
            // reports is answered from its reply, once.
            let waiting = conn
                .approvals(ApprovalFilter::session(&f.session_id))
                .await
                .unwrap_or_default();
            if !f.request.is_finished() {
                for approval in waiting {
                    if !f.handled.insert(approval.key()) {
                        continue;
                    }
                    match conn.0.on_approval.as_ref().and_then(|h| h(&approval)) {
                        Some(decision) => {
                            Box::pin(approval.apply(decision)).await?;
                        }
                        None => {
                            let mut run = Run::new(conn.clone(), &approval.run_id);
                            run.agent = f.agent.name.clone();
                            run.session_id = f.session_id.clone();
                            run.status = "paused".into();
                            run.pending = vec![approval];
                            drop(f);
                            run.flight = Some(flight);
                            return Ok(run);
                        }
                    }
                }
            }
            if deadline.is_some_and(|d| Instant::now() >= d) {
                anyhow::bail!("the run of {} is still waiting", f.agent.name);
            }
        }
    }
}

/// A conversation with one agent: every message is sent with what came before.
#[derive(Clone)]
pub struct Session {
    agent: AgentRef,
    id: Arc<Mutex<Option<String>>>,
    max_turns: Option<u32>,
}

impl Session {
    /// The most turns a new session takes.
    pub fn max_turns(mut self, turns: u32) -> Self {
        self.max_turns = Some(turns);
        self
    }

    /// The session's id, making the session on the server the first time.
    pub async fn id(&self) -> anyhow::Result<String> {
        let mut id = self.id.lock().await;
        if let Some(existing) = id.as_ref() {
            return Ok(existing.clone());
        }
        let body = match self.max_turns {
            Some(t) => json!({"max_turns": t}),
            None => json!({}),
        };
        let made = self
            .agent
            .conn
            .send(&self.agent.path("/sessions"), &body, None, None)
            .await?;
        let new_id = made["id"]
            .as_str()
            .ok_or_else(|| anyhow::anyhow!("the control plane sent no session id"))?
            .to_string();
        *id = Some(new_id.clone());
        Ok(new_id)
    }

    /// Send a message; returns when the run finishes or pauses. It runs the agent with its tools.
    pub async fn send(&self, message: &str) -> anyhow::Result<Run> {
        let options = RunOptions {
            session_id: Some(self.id().await?),
            ..Default::default()
        };
        self.agent.run_with(message, options).await
    }

    pub async fn stream(&self, message: &str) -> anyhow::Result<RunStream> {
        let options = RunOptions {
            session_id: Some(self.id().await?),
            ..Default::default()
        };
        self.agent.stream(message, options).await
    }

    /// What this conversation's runs are waiting for.
    pub async fn approvals(&self) -> anyhow::Result<Vec<Approval>> {
        let id = self.id().await?;
        self.agent.conn.approvals(ApprovalFilter::session(id)).await
    }

    /// The session as the server keeps it: messages, turns, tokens and cost.
    pub async fn history(&self) -> anyhow::Result<Value> {
        let id = self.id().await?;
        self.agent
            .conn
            .get(&self.agent.path(&format!("/sessions/{}", seg(&id))))
            .await
    }

    pub async fn delete(&self) -> anyhow::Result<()> {
        let id = self.id().await?;
        let path = self.agent.path(&format!("/sessions/{}", seg(&id)));
        self.agent
            .conn
            .0
            .client
            .call_json(Method::DELETE, &path, None, None)
            .await?;
        Ok(())
    }
}

/// One run of an agent or a recipe, as last seen.
#[derive(Clone)]
pub struct Run {
    conn: Connection,
    flight: Option<Arc<Mutex<Flight>>>,
    pub id: String,
    pub agent: String,
    pub session_id: String,
    pub kind: String,
    pub status: String,
    /// The answer of a completed run: a string for an agent, the output object for a recipe.
    pub output: Value,
    pub error: String,
    pub usage: Value,
    pub content_withheld: bool,
    pub result_blocked: bool,
    pub pending: Vec<Approval>,
    pub raw: Value,
}

impl std::fmt::Debug for Run {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Run")
            .field("id", &self.id)
            .field("status", &self.status)
            .field("agent", &self.agent)
            .field("session_id", &self.session_id)
            .field("pending", &self.pending.len())
            .finish()
    }
}

impl Run {
    fn new(conn: Connection, id: &str) -> Self {
        Run {
            conn,
            flight: None,
            id: id.to_string(),
            agent: String::new(),
            session_id: String::new(),
            kind: "agent".into(),
            status: "running".into(),
            output: Value::Null,
            error: String::new(),
            usage: Value::Null,
            content_withheld: false,
            result_blocked: false,
            pending: Vec::new(),
            raw: Value::Null,
        }
    }

    pub fn paused(&self) -> bool {
        self.status == "paused"
    }

    pub fn completed(&self) -> bool {
        self.status == "completed"
    }

    /// The run does not move again.
    pub fn finished(&self) -> bool {
        matches!(
            self.status.as_str(),
            "completed" | "failed" | "cancelled" | "stalled" | "stopped"
        )
    }

    /// The output as text (JSON for a recipe's object).
    pub fn text(&self) -> String {
        match &self.output {
            Value::String(s) => s.clone(),
            Value::Null => String::new(),
            other => other.to_string(),
        }
    }

    fn finish_from_reply(&mut self, reply: &Value) {
        self.status = "completed".into();
        self.pending.clear();
        self.output = reply["response"].clone();
        self.usage = reply["usage"].clone();
        if let Some(s) = reply["session_id"].as_str().filter(|s| !s.is_empty()) {
            self.session_id = s.to_string();
        }
        if let Some(id) = reply["trace_id"].as_str().filter(|s| !s.is_empty()) {
            self.id = id.to_string();
        }
        self.raw = reply.clone();
    }

    /// Ask the server where the run stands.
    pub async fn refresh(&mut self) -> anyhow::Result<()> {
        if let Some(flight) = self.flight.clone() {
            let finished = flight.lock().await.request.is_finished();
            if finished {
                let result = Flight::drive(flight, None).await?;
                self.land(result);
            } else {
                self.pending = self
                    .conn
                    .approvals(ApprovalFilter::session(&self.session_id))
                    .await?;
                self.status = if self.pending.is_empty() {
                    "running".into()
                } else {
                    "paused".into()
                };
            }
            return Ok(());
        }
        anyhow::ensure!(!self.id.is_empty(), "this run has no id");
        let view = self
            .conn
            .get(&format!("/api/v1/runs/{}", seg(&self.id)))
            .await?;
        for (field, key) in [
            (&mut self.status, "status"),
            (&mut self.kind, "kind"),
            (&mut self.agent, "agent"),
            (&mut self.session_id, "session_id"),
        ] {
            if let Some(v) = view[key].as_str().filter(|v| !v.is_empty()) {
                *field = v.to_string();
            }
        }
        self.output = view["result"].clone();
        self.error = text(&view, "error");
        self.content_withheld = view["content_withheld"].as_bool().unwrap_or(false);
        self.result_blocked = view["result_blocked"].as_bool().unwrap_or(false);
        self.pending = view["pending"]
            .as_array()
            .map(|items| {
                items
                    .iter()
                    .map(|item| Approval::new(self.conn.clone(), item.clone()))
                    .collect()
            })
            .unwrap_or_default();
        self.raw = view;
        Ok(())
    }

    fn absorb(&mut self, other: Run) {
        self.status = other.status;
        self.output = other.output;
        self.error = other.error;
        self.usage = other.usage;
        self.content_withheld = other.content_withheld;
        self.result_blocked = other.result_blocked;
        self.pending = other.pending;
        self.raw = other.raw;
        if !other.session_id.is_empty() {
            self.session_id = other.session_id;
        }
        if !other.agent.is_empty() {
            self.agent = other.agent;
        }
    }

    fn land(&mut self, result: Run) {
        self.flight = None;
        if !result.id.is_empty() {
            self.id = result.id.clone();
        }
        self.absorb(result);
    }

    fn follow(&mut self, result: Run) {
        if result.flight.is_none() {
            self.land(result);
        } else {
            self.id = result.id;
            self.status = result.status;
            self.pending = result.pending;
        }
    }

    async fn after_decision(&mut self, outcome: Run) -> anyhow::Result<()> {
        match self.flight.clone() {
            None => self.absorb(outcome),
            // The decision released the call the open request is waiting on: follow the request.
            Some(flight) => {
                let result = Flight::drive(flight, None).await?;
                self.follow(result);
            }
        }
        Ok(())
    }

    /// Put what a paused run waits for to the approval handler, until it ends or the handler leaves one.
    async fn answer(&mut self) -> anyhow::Result<()> {
        let Some(handler) = self.conn.0.on_approval.clone() else {
            return Ok(());
        };
        for _ in 0..MAX_DECISIONS {
            if !self.paused() {
                break;
            }
            let Some(approval) = self.pending.first().cloned() else {
                break;
            };
            let Some(decision) = handler(&approval) else {
                break;
            };
            let outcome = approval.apply(decision).await?;
            self.after_decision(outcome).await?;
        }
        Ok(())
    }

    /// What this run is waiting for now (a recipe run's includes its sub-recipes').
    pub async fn approvals(&mut self) -> anyhow::Result<Vec<Approval>> {
        let filter = if self.flight.is_some() {
            ApprovalFilter::session(&self.session_id)
        } else {
            ApprovalFilter::run(&self.id)
        };
        self.pending = self.conn.approvals(filter).await?;
        Ok(self.pending.clone())
    }

    async fn only_approval(&mut self) -> anyhow::Result<Approval> {
        if self.pending.is_empty() {
            self.approvals().await?;
        }
        match self.pending.as_slice() {
            [one] => Ok(one.clone()),
            [] => anyhow::bail!("run {} is waiting for nothing", self.id),
            many => anyhow::bail!(
                "run {} is waiting for {} approvals: pick one from approvals() and decide it",
                self.id,
                many.len()
            ),
        }
    }

    /// Approve the one thing this run is waiting for.
    pub async fn approve(&mut self, comment: Option<&str>) -> anyhow::Result<()> {
        let outcome = self.only_approval().await?.approve(comment).await?;
        self.after_decision(outcome).await
    }

    /// Refuse the one thing this run is waiting for.
    pub async fn reject(&mut self, reason: Option<&str>) -> anyhow::Result<()> {
        let outcome = self.only_approval().await?.reject(reason).await?;
        self.after_decision(outcome).await
    }

    /// Wait until the run finishes, or pauses on something that was not waiting when this was called.
    pub async fn wait(&mut self, timeout: Option<Duration>) -> anyhow::Result<()> {
        let before: HashSet<String> = self.pending.iter().map(Approval::key).collect();
        let deadline = timeout.map(|t| Instant::now() + t);
        if let Some(flight) = self.flight.clone() {
            let result = Flight::drive(flight, deadline).await?;
            self.follow(result);
            return Ok(());
        }
        loop {
            self.refresh().await?;
            if self.finished()
                || self.status == "interrupted"
                || (self.paused() && self.pending.iter().any(|a| !before.contains(&a.key())))
            {
                return Ok(());
            }
            if deadline.is_some_and(|d| Instant::now() >= d) {
                anyhow::bail!("run {} is still {}", self.id, self.status);
            }
            tokio::time::sleep(self.conn.0.poll_interval).await;
        }
    }
}

/// One thing waiting for a person: `tool_approval`, `budget_extension`, `resume_guidance` or `recipe_gate`.
#[derive(Clone)]
pub struct Approval {
    conn: Connection,
    pub id: String,
    pub record_id: String,
    pub gate: String,
    pub kind: String,
    pub run_id: String,
    pub session_id: String,
    pub agent: String,
    pub recipe: String,
    pub step: String,
    pub title: String,
    pub requested_at: String,
    pub requested_by: String,
    /// What is being asked. `Null` when this reader may not see content (`content_withheld`).
    pub details: Value,
    pub content_withheld: bool,
    pub signature_required: bool,
    /// The item as the server sent it.
    pub raw: Value,
}

impl std::fmt::Debug for Approval {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Approval")
            .field("id", &self.id)
            .field("gate", &self.gate)
            .field("title", &self.title)
            .finish()
    }
}

impl Approval {
    fn new(conn: Connection, raw: Value) -> Self {
        let id = text(&raw, "id");
        let or = |v: String, other: &str| if v.is_empty() { other.to_string() } else { v };
        Approval {
            conn,
            record_id: or(text(&raw, "record_id"), &id),
            id,
            gate: text(&raw, "gate"),
            kind: or(text(&raw, "kind"), "agent"),
            run_id: text(&raw, "run_id"),
            session_id: text(&raw, "session_id"),
            agent: text(&raw, "agent"),
            recipe: text(&raw, "recipe"),
            step: text(&raw, "step"),
            title: or(text(&raw, "title"), &text(&raw, "gate")),
            requested_at: text(&raw, "requested_at"),
            requested_by: text(&raw, "requested_by"),
            details: raw["details"].clone(),
            content_withheld: raw["content_withheld"].as_bool().unwrap_or(false),
            signature_required: raw["signature_required"].as_bool().unwrap_or(false),
            raw,
        }
    }

    /// The calls a tool approval is about: each has `name` and `arguments`.
    pub fn tool_calls(&self) -> Vec<Value> {
        self.details["tool_calls"]
            .as_array()
            .cloned()
            .unwrap_or_default()
    }

    /// The same run can pause again at the same gate on a later turn: the turn tells them apart.
    pub fn key(&self) -> String {
        let calls: Vec<Value> = self.tool_calls().iter().map(|c| c["id"].clone()).collect();
        json!([self.gate, self.record_id, self.details["turn"], calls]).to_string()
    }

    /// Approve it. Returns the run as it stands afterwards: finished, paused again, or still going.
    pub async fn approve(&self, comment: Option<&str>) -> anyhow::Result<Run> {
        self.conn.decide(self, true, comment, None).await
    }

    /// Approve a budget pause, raising the budget by `extend`.
    pub async fn approve_extending(
        &self,
        comment: Option<&str>,
        extend: &Value,
    ) -> anyhow::Result<Run> {
        self.conn.decide(self, true, comment, Some(extend)).await
    }

    /// Refuse it.
    pub async fn reject(&self, reason: Option<&str>) -> anyhow::Result<Run> {
        self.conn.decide(self, false, reason, None).await
    }

    pub async fn apply(&self, decision: Decision) -> anyhow::Result<Run> {
        match decision {
            Decision::Approve { comment, extend } => {
                self.conn
                    .decide(self, true, comment.as_deref(), extend.as_ref())
                    .await
            }
            Decision::Reject { reason } => self.reject(reason.as_deref()).await,
        }
    }
}

/// One thing that happened in a streamed run.
#[derive(Debug, Clone, Default)]
pub struct StreamEvent {
    /// `turn_start`, `token`, `thinking_token`, `tool_call_start`, `tool_call_end`, `turn_end`,
    /// `approval_needed` (see `approvals`), `done` (`content` is the final answer), `error`, or a budget or
    /// context notice.
    pub kind: String,
    pub content: String,
    pub tool_call: Value,
    pub tool_result: Value,
    pub approvals: Vec<Approval>,
    pub raw: Value,
}

/// The events of one run, read with [`Self::next`]. [`Self::run`] is filled in as the run reports itself.
pub struct RunStream {
    agent: AgentRef,
    session_id: String,
    pub run: Run,
    response: Option<reqwest::Response>,
    buffer: Vec<u8>,
    data: Option<String>,
    queue: std::collections::VecDeque<StreamEvent>,
    tokens: String,
    pause: Option<Value>,
    ended_at: Option<Instant>,
    held: HashSet<String>,
    to_handle: Vec<Approval>,
    /// A reported pause is put to the handler on the next read, once the caller has seen the event.
    answer_next: bool,
    done: bool,
}

impl RunStream {
    async fn open(agent: AgentRef, body: Value) -> anyhow::Result<Self> {
        let session_id = text(&body, "session_id");
        let mut run = Run::new(agent.conn.clone(), "");
        run.agent = agent.name.clone();
        run.session_id = session_id.clone();
        let client = &agent.conn.0.client;
        let request = client
            .authed_request(client.http.post(client.url(&agent.path("/invoke/stream"))))
            .header(reqwest::header::ACCEPT, "text/event-stream")
            .timeout(STREAM_LIMIT)
            .json(&body);
        let response = tokio::time::timeout(agent.conn.0.run_timeout, request.send())
            .await
            .map_err(|_| anyhow::anyhow!("the server did not answer in time"))??;
        let mut stream = RunStream {
            agent,
            session_id,
            run,
            response: None,
            buffer: Vec::new(),
            data: None,
            queue: Default::default(),
            tokens: String::new(),
            pause: None,
            ended_at: None,
            held: HashSet::new(),
            to_handle: Vec::new(),
            answer_next: false,
            done: false,
        };
        let status = response.status();
        let is_stream = response
            .headers()
            .get(reqwest::header::CONTENT_TYPE)
            .and_then(|v| v.to_str().ok())
            .is_some_and(|v| v.contains("text/event-stream"));
        if status.is_success() && is_stream {
            stream.response = Some(response);
            return Ok(stream);
        }
        let headers = response.headers().clone();
        let body = response.text().await?;
        // A pause found before anything was sent is answered as one JSON reply.
        let reply = if status.is_success() {
            serde_json::from_str::<Value>(&body).unwrap_or(Value::Null)
        } else {
            let error = failure(status.as_u16(), &body, &headers);
            paused_reply(&error).ok_or(error)?
        };
        if reply["status"] != "paused" {
            return Err(stream.interrupted("the server answered without a stream"));
        }
        stream.pause = Some(reply);
        Ok(stream)
    }

    fn interrupted(&self, message: &str) -> anyhow::Error {
        StreamInterrupted {
            run_id: self.run.id.clone(),
            message: message.to_string(),
        }
        .into()
    }

    /// The next event, or `None` when the stream is over.
    pub async fn next(&mut self) -> anyhow::Result<Option<StreamEvent>> {
        loop {
            if let Some(event) = self.queue.pop_front() {
                return Ok(Some(event));
            }
            // An approval is put to the handler after the caller has seen it.
            if !self.to_handle.is_empty() {
                let approval = self.to_handle.remove(0);
                if let Some(decision) = self
                    .agent
                    .conn
                    .0
                    .on_approval
                    .as_ref()
                    .and_then(|h| h(&approval))
                {
                    approval.apply(decision).await?;
                }
                continue;
            }
            if std::mem::take(&mut self.answer_next) {
                self.answer_pause().await?;
                continue;
            }
            if self.done {
                return Ok(None);
            }
            if self.response.is_none() {
                self.finish().await?;
                continue;
            }
            if self.ended_at.is_some_and(|at| at.elapsed() >= CLOSE_GRACE) {
                self.response = None;
                continue;
            }
            let wait = self.agent.conn.0.poll_interval.min(CLOSE_GRACE);
            let response = self.response.as_mut().expect("checked above");
            match tokio::time::timeout(wait, response.chunk()).await {
                Err(_) => {
                    if self.ended_at.is_none() {
                        self.look_for_held().await;
                    }
                }
                Ok(Ok(Some(chunk))) => self.feed(&chunk),
                Ok(Ok(None)) => {
                    if let Some(data) = self.data.take() {
                        self.frame(&data);
                    }
                    self.response = None;
                }
                Ok(Err(e)) => {
                    if self.ended_at.is_none() {
                        return Err(e.into());
                    }
                    self.response = None;
                }
            }
        }
    }

    /// The stream is over: report a pause, or refuse to call an unfinished run finished.
    async fn finish(&mut self) -> anyhow::Result<()> {
        if let Some(info) = self.pause.take() {
            if let Some(id) = info["trace_id"]
                .as_str()
                .or_else(|| info["trace"]["trace_id"].as_str())
            {
                self.run.id = id.to_string();
            }
            if let Some(s) = info["session_id"].as_str().filter(|s| !s.is_empty()) {
                self.run.session_id = s.to_string();
            }
            self.run.status = "paused".into();
            if self.run.id.is_empty() {
                return Err(
                    self.interrupted("the run paused and the server did not say which run it is")
                );
            }
            let approvals = self.run.approvals().await?;
            self.run.raw = info.clone();
            self.queue.push_back(StreamEvent {
                kind: "approval_needed".into(),
                approvals,
                raw: info,
                ..Default::default()
            });
            self.answer_next = true;
            self.done = true;
            return Ok(());
        }
        self.done = true;
        if !matches!(self.run.status.as_str(), "completed" | "failed") {
            return Err(self.interrupted("the stream ended before the run said how it ended"));
        }
        Ok(())
    }

    /// After a pause was reported, put it to the handler; a decided run's end arrives as `done`.
    async fn answer_pause(&mut self) -> anyhow::Result<()> {
        self.run.answer().await?;
        if self.run.completed() {
            self.queue.push_back(StreamEvent {
                kind: "done".into(),
                content: self.run.text(),
                raw: self.run.raw.clone(),
                ..Default::default()
            });
        }
        Ok(())
    }

    async fn look_for_held(&mut self) {
        let Ok(waiting) = self
            .agent
            .conn
            .approvals(ApprovalFilter::session(&self.session_id))
            .await
        else {
            return;
        };
        let fresh: Vec<Approval> = waiting
            .into_iter()
            .filter(|a| self.held.insert(a.key()))
            // A run the control plane executes says it paused on the stream itself.
            .filter(|a| a.run_id != self.run.id)
            .collect();
        if fresh.is_empty() {
            return;
        }
        if self.agent.conn.0.on_approval.is_some() {
            self.to_handle.extend(fresh.iter().cloned());
        }
        self.queue.push_back(StreamEvent {
            kind: "approval_needed".into(),
            approvals: fresh,
            ..Default::default()
        });
    }

    fn feed(&mut self, chunk: &[u8]) {
        self.buffer.extend_from_slice(chunk);
        while let Some(end) = self.buffer.iter().position(|b| *b == b'\n') {
            let line: Vec<u8> = self.buffer.drain(..=end).collect();
            let line = String::from_utf8_lossy(&line);
            let line = line.trim_end_matches(['\n', '\r']);
            if line.is_empty() {
                if let Some(data) = self.data.take() {
                    self.frame(&data);
                }
            } else if let Some(value) = line.strip_prefix("data:") {
                let value = value.strip_prefix(' ').unwrap_or(value);
                match &mut self.data {
                    Some(data) => {
                        data.push('\n');
                        data.push_str(value);
                    }
                    None => self.data = Some(value.to_string()),
                }
            }
        }
    }

    fn frame(&mut self, data: &str) {
        if self.ended_at.is_some() {
            return;
        }
        let Ok(frame) = serde_json::from_str::<Value>(data) else {
            return;
        };
        if !frame.is_object() {
            return;
        }
        let mut kind = text(&frame, "type");
        let mut tool_call = frame["tool_call"].clone();
        let mut tool_result = frame["tool_result"].clone();
        // A hosted agent process names its tool frames differently from the control plane's own loop.
        match kind.as_str() {
            "tool_call" => {
                tool_call = json!({"name": frame["name"], "arguments": frame["args"]});
                kind = "tool_call_start".into();
            }
            "tool_result" => {
                tool_result = json!({"name": frame["name"], "content": frame["result"]});
                kind = "tool_call_end".into();
            }
            _ => {}
        }
        if let Some(id) = frame["trace"]["trace_id"]
            .as_str()
            .filter(|s| !s.is_empty())
        {
            self.run.id = id.to_string();
        }
        if let Some(s) = frame["trace"]["session_id"]
            .as_str()
            .filter(|s| !s.is_empty())
        {
            self.run.session_id = s.to_string();
        }
        if matches!(kind.as_str(), "paused" | "budget_paused" | "stall_paused") {
            self.pause = Some(frame);
            return;
        }
        let mut content = ["content", "err", "error"]
            .iter()
            .find_map(|k| frame[*k].as_str().filter(|s| !s.is_empty()))
            .unwrap_or_default()
            .to_string();
        match kind.as_str() {
            "turn_start" => self.tokens.clear(),
            "token" => self.tokens.push_str(&content),
            "done" => {
                if content.is_empty() {
                    content = self.tokens.clone(); // a hosted agent's done frame carries no answer
                }
                self.run.status = "completed".into();
                self.run.output = json!(content);
                self.run.usage = if frame["trace"]["usage"].is_null() {
                    frame["usage"].clone()
                } else {
                    frame["trace"]["usage"].clone()
                };
                self.ended_at = Some(Instant::now());
            }
            "error" => {
                self.run.status = "failed".into();
                self.run.error = content.clone();
                self.ended_at = Some(Instant::now());
            }
            _ => {}
        }
        self.queue.push_back(StreamEvent {
            kind,
            content,
            tool_call,
            tool_result,
            approvals: Vec::new(),
            raw: frame,
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::{fake_control_plane, json as reply, Reply, Routes};

    fn approval(gate: &str, signature: bool) -> Value {
        let recipe = gate == "recipe_gate";
        json!({"id": if recipe { "r1:pay" } else { "r1" }, "record_id": if recipe { "r1:pay" } else { "r1" }, "gate": gate,
            "kind": if recipe { "recipe" } else { "agent" }, "run_id": "r1", "agent": "bot", "title": "bot wants to run a tool",
            "signature_required": signature,
            "details": {"turn": 1, "tool_calls": [{"id": "c1", "name": "refund", "arguments": {"amount": 4}}]},
            "decide": {"method": "POST", "path": if recipe { "/api/v1/approvals/r1/pay" } else { "/api/v1/agents/bot/runs/r1/resume" },
                       "note_field": if recipe { "comments" } else { "note" }}})
    }

    const RESUME: &str = "POST /api/v1/agents/bot/runs/r1/resume";

    fn paused(item: Value) -> Routes {
        Routes::from([
            (
                "POST /api/v1/agents/bot/invoke".to_string(),
                reply(
                    202,
                    json!({"status": "paused", "trace_id": "r1", "session_id": "s1"}),
                ),
            ),
            (
                "GET /api/v1/approvals/pending?run_id=r1".to_string(),
                reply(200, json!({"approvals": [item]})),
            ),
            (
                RESUME.to_string(),
                reply(
                    200,
                    json!({"status": "completed", "response": "done", "trace_id": "r1"}),
                ),
            ),
        ])
    }

    fn open(url: &str) -> ConnectionBuilder {
        connect(url)
            .token("t")
            .poll_interval(Duration::from_millis(20))
    }

    #[test]
    fn a_connection_url_takes_no_credential_and_nothing_unknown() {
        for bad in [
            "http://h?api_key=s",
            "http://h?token=s",
            "http://user:s@h",
            "h:8080",
            "ftp://h",
            "http://h?kitchen=a&auth=sso",
        ] {
            assert!(connect(bad).open().is_err(), "{bad}");
        }
        assert!(connect("http://h?kitchen=a").kitchen("b").open().is_err());
        assert!(connect("http://h").api_key("a").token("b").open().is_err());
        assert_eq!(
            connect("http://h?kitchen=gxp")
                .open()
                .unwrap()
                .client()
                .kitchen(),
            "gxp"
        );
    }

    #[tokio::test]
    async fn filters_become_query_parameters() {
        let (url, log) = fake_control_plane(Routes::new()).await;
        let conn = open(&url).open().unwrap();
        let filter = ApprovalFilter {
            run: Some("r 1".into()),
            session: Some("s&1".into()),
            agent: Some("bot".into()),
            gate: Some("recipe_gate".into()),
            limit: Some(5),
        };
        assert!(conn.approvals(filter).await.is_err());
        assert_eq!(log.last().path, "/api/v1/approvals/pending?run_id=r+1&session_id=s%261&agent=bot&gate=recipe_gate&limit=5");
        assert_eq!(log.last().headers["authorization"], "Bearer t");
    }

    #[tokio::test]
    async fn a_comment_travels_in_the_field_the_server_names() {
        let (url, log) = fake_control_plane(paused(approval("tool_approval", false))).await;
        let mut run = open(&url)
            .open()
            .unwrap()
            .agent("bot")
            .run("go")
            .await
            .unwrap();
        assert!(run.paused());
        assert_eq!(run.pending[0].tool_calls()[0]["name"], "refund");
        run.reject(Some("too much")).await.unwrap();
        let sent = log
            .all()
            .into_iter()
            .find(|s| format!("{} {}", s.method, s.path) == RESUME)
            .unwrap();
        assert_eq!(sent.body, json!({"approved": false, "note": "too much"}));
        assert!(run.completed() && run.text() == "done");
    }

    #[tokio::test]
    async fn a_decision_path_outside_the_api_is_refused() {
        let mut item = approval("tool_approval", false);
        item["decide"]["path"] = json!("https://elsewhere.example/steal");
        let (url, log) = fake_control_plane(paused(item)).await;
        let run = open(&url)
            .open()
            .unwrap()
            .agent("bot")
            .run("go")
            .await
            .unwrap();
        assert!(run.pending[0]
            .approve(None)
            .await
            .unwrap_err()
            .to_string()
            .contains("how this approval is decided"));
        assert!(!log.calls().contains(&RESUME.to_string()));
    }

    #[tokio::test]
    async fn the_handler_decides_or_leaves_it() {
        let (url, log) = fake_control_plane(paused(approval("tool_approval", false))).await;
        let left = open(&url)
            .on_approval(|_| None)
            .open()
            .unwrap()
            .agent("bot")
            .run("go")
            .await
            .unwrap();
        assert!(left.paused() && !log.calls().contains(&RESUME.to_string()));
        let done = open(&url)
            .on_approval(|a| (a.tool_calls()[0]["name"] == "refund").then(Decision::approve))
            .open()
            .unwrap()
            .agent("bot")
            .run("go")
            .await
            .unwrap();
        assert!(done.completed() && log.calls().contains(&RESUME.to_string()));
    }

    fn signing(reauth: &str) -> Routes {
        let mut routes = paused(approval("tool_approval", true));
        routes.insert(
            "POST /api/v1/signatures/challenge".into(),
            reply(
                200,
                json!({"reauth": reauth, "subject": {"digest": "d1", "title": "Decide"}}),
            ),
        );
        routes
    }

    #[tokio::test]
    async fn signing_with_a_password_covers_what_the_decision_carries() {
        let mut routes = signing("password");
        routes.insert(
            "POST /api/v1/signatures/token".into(),
            reply(200, json!({"signing_token": "tok-1"})),
        );
        let (url, log) = fake_control_plane(routes).await;
        let mut run = open(&url)
            .on_sign(|p| (p.method == SignMethod::Password).then(|| "pw".to_string()))
            .open()
            .unwrap()
            .agent("bot")
            .run("go")
            .await
            .unwrap();
        run.approve(Some("because")).await.unwrap();
        let all = log.all();
        let challenge = all
            .iter()
            .find(|s| s.path == "/api/v1/signatures/challenge")
            .unwrap();
        assert_eq!(
            challenge.body,
            json!({"gate": "tool_approval", "record_id": "r1", "meaning": "approved", "payload": {"note": "because"}})
        );
        assert_eq!(
            all.iter()
                .find(|s| s.path.ends_with("/resume"))
                .unwrap()
                .headers["x-signing-token"],
            "tok-1"
        );
    }

    #[tokio::test]
    async fn single_sign_on_and_sign_in_browser_use_the_device_flow_and_never_send_a_password() {
        for (reauth, in_browser) in [("oidc", false), ("saml", false), ("password", true)] {
            let mut routes = signing(reauth);
            routes.insert("POST /api/v1/signatures/device".into(), reply(201, json!({"device_code": "dc", "user_code": "WXYZ", "verification_url_complete": "https://x/sign/k/WXYZ", "interval": 0.01, "expires_in": 30})));
            routes.insert(
                "POST /api/v1/signatures/device/token".into(),
                reply(200, json!({"signing_token": "tok-sso"})),
            );
            let (url, log) = fake_control_plane(routes).await;
            let shown = Arc::new(std::sync::Mutex::new(Vec::new()));
            let seen = shown.clone();
            let mut run = open(&url)
                .sign_in_browser(in_browser)
                .on_sign(move |p| {
                    seen.lock().unwrap().push((p.method, p.user_code.clone()));
                    None
                })
                .open()
                .unwrap()
                .agent("bot")
                .run("go")
                .await
                .unwrap();
            run.approve(None).await.unwrap();
            assert_eq!(
                *shown.lock().unwrap(),
                vec![(SignMethod::Device, "WXYZ".to_string())],
                "{reauth}"
            );
            assert!(
                !log.calls()
                    .iter()
                    .any(|c| c == "POST /api/v1/signatures/token"),
                "{reauth}"
            );
            assert_eq!(
                log.all()
                    .iter()
                    .find(|s| s.path.ends_with("/resume"))
                    .unwrap()
                    .headers["x-signing-token"],
                "tok-sso"
            );
        }
    }

    #[tokio::test]
    async fn nothing_is_decided_without_a_signature() {
        let mut denied = signing("oidc");
        denied.insert("POST /api/v1/signatures/device".into(), reply(201, json!({"device_code": "dc", "user_code": "U", "verification_url": "u", "interval": 0.01, "expires_in": 30})));
        denied.insert(
            "POST /api/v1/signatures/device/token".into(),
            reply(400, json!({"error": "access_denied"})),
        );
        for (routes, handler, code) in [
            (denied, true, "access_denied"),
            (signing("oidc"), true, "device_signing_unavailable"),
            (signing("password"), true, "signature_declined"),
            (signing("password"), false, "signature_required"),
        ] {
            let (url, log) = fake_control_plane(routes).await;
            let mut builder = open(&url);
            if handler {
                builder = builder.on_sign(|_| None);
            }
            let mut run = builder
                .open()
                .unwrap()
                .agent("bot")
                .run("go")
                .await
                .unwrap();
            let err = run.approve(None).await.unwrap_err();
            assert_eq!(
                err.downcast_ref::<SignatureRequired>()
                    .map(|e| e.code.as_str()),
                Some(code),
                "{err}"
            );
            assert!(!log.calls().contains(&RESUME.to_string()), "{code}");
        }
    }

    fn event_stream(frames: &[Value]) -> Routes {
        let body = frames
            .iter()
            .map(|f| format!(": ping\n\ndata: {f}\n\n"))
            .collect::<String>();
        Routes::from([(
            "POST /api/v1/agents/bot/invoke/stream".to_string(),
            Reply::Events(body),
        )])
    }

    async fn drain(stream: &mut RunStream) -> anyhow::Result<Vec<StreamEvent>> {
        let mut out = Vec::new();
        while let Some(e) = stream.next().await? {
            out.push(e);
        }
        Ok(out)
    }

    #[tokio::test]
    async fn a_stream_reads_the_loop_and_a_hosted_process_alike() {
        let routes = event_stream(&[
            json!({"type": "turn_start"}),
            json!({"type": "tool_call", "name": "refund", "args": {"amount": 4}}),
            json!({"type": "tool_result", "name": "refund", "result": "issued"}),
            json!({"type": "token", "content": "All "}),
            json!({"type": "token", "content": "done"}),
            json!({"type": "done", "usage": {"total_tokens": 3}}),
        ]);
        let (url, _) = fake_control_plane(routes).await;
        let mut stream = open(&url)
            .open()
            .unwrap()
            .agent("bot")
            .stream("go", RunOptions::default())
            .await
            .unwrap();
        let events = drain(&mut stream).await.unwrap();
        let kinds: Vec<&str> = events.iter().map(|e| e.kind.as_str()).collect();
        assert_eq!(
            kinds,
            [
                "turn_start",
                "tool_call_start",
                "tool_call_end",
                "token",
                "token",
                "done"
            ]
        );
        assert_eq!(
            events[1].tool_call,
            json!({"name": "refund", "arguments": {"amount": 4}})
        );
        assert!(stream.run.completed());
        assert_eq!(
            (stream.run.text(), stream.run.usage["total_tokens"].as_u64()),
            ("All done".to_string(), Some(3))
        );
    }

    #[tokio::test]
    async fn a_stream_that_stops_early_is_not_a_finished_run() {
        let (url, _) =
            fake_control_plane(event_stream(&[json!({"type": "token", "content": "half"})])).await;
        let mut stream = open(&url)
            .open()
            .unwrap()
            .agent("bot")
            .stream("go", RunOptions::default())
            .await
            .unwrap();
        let err = drain(&mut stream).await.unwrap_err();
        assert!(err.downcast_ref::<StreamInterrupted>().is_some(), "{err}");
        assert!(!stream.run.completed());
    }

    #[tokio::test]
    async fn a_streamed_pause_is_announced_once_and_answered() {
        let mut routes = paused(approval("tool_approval", false));
        routes.extend(event_stream(&[
            json!({"type": "turn_start"}),
            json!({"type": "paused", "trace": {"trace_id": "r1", "session_id": "s1"}}),
        ]));
        let (url, log) = fake_control_plane(routes).await;
        let mut stream = open(&url)
            .on_approval(|_| Some(Decision::approve()))
            .open()
            .unwrap()
            .agent("bot")
            .stream("go", RunOptions::default())
            .await
            .unwrap();
        let kinds: Vec<String> = drain(&mut stream)
            .await
            .unwrap()
            .into_iter()
            .map(|e| e.kind)
            .collect();
        assert_eq!(kinds, ["turn_start", "approval_needed", "done"]);
        assert_eq!(
            log.calls().iter().filter(|c| c.as_str() == RESUME).count(),
            1
        );
        assert!(stream.run.completed() && stream.run.session_id == "s1");
    }
}
