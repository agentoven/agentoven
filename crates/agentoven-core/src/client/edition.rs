//! What a caller sees when it uses an AgentOven Pro command against a community server.
//!
//! The SDK and CLI carry every command, the Pro ones included, so one client works with either edition.
//! A community server has no route for a Pro feature, and its router answers a bare
//! `404 page not found`, which says nothing useful. When a request gets exactly that answer, the client
//! asks `GET /api/v1/info` which edition it is talking to; on the community edition the failure becomes a
//! [`ProFeatureRequired`] that says so and how to reach us. An entity that is not found (a JSON 404) is
//! left alone.

use std::fmt;

/// Where to ask about AgentOven Pro.
pub const PRO_CONTACT_EMAIL: &str = "agentoven@techdwarfs.com";
/// The page that describes the editions.
pub const PRO_CONTACT_URL: &str = "https://agentoven.dev/pricing";

/// The line every Pro refusal ends with.
pub fn pro_contact_line() -> String {
    format!("To use it, contact us at {PRO_CONTACT_EMAIL} ({PRO_CONTACT_URL}).")
}

/// A request reached a community server for a route only AgentOven Pro serves.
#[derive(Debug, Clone)]
pub struct ProFeatureRequired {
    pub method: String,
    pub path: String,
    /// The edition the server reported (`community`).
    pub edition: String,
}

impl fmt::Display for ProFeatureRequired {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "{} {} is an AgentOven Pro feature, and this server runs the {} edition. {}",
            self.method,
            self.path,
            self.edition,
            pro_contact_line()
        )
    }
}

impl std::error::Error for ProFeatureRequired {}

/// Whether a 404 body is the router's own "no such route" answer rather than a handler's JSON error.
pub(crate) fn is_router_miss(status: u16, body: &str) -> bool {
    status == 404 && body.trim() == "404 page not found"
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_the_routers_own_404_counts() {
        assert!(is_router_miss(404, "404 page not found\n"));
        assert!(!is_router_miss(404, r#"{"error":"agent not found: x"}"#));
        assert!(!is_router_miss(405, "404 page not found"));
    }

    #[test]
    fn the_message_names_the_route_and_the_contact() {
        let e = ProFeatureRequired {
            method: "GET".into(),
            path: "/api/v1/scenarios".into(),
            edition: "community".into(),
        };
        let s = e.to_string();
        assert!(s.contains("GET /api/v1/scenarios"), "{s}");
        assert!(s.contains(PRO_CONTACT_EMAIL), "{s}");
        assert!(s.contains("community edition"), "{s}");
    }
}
