"""Fail closed until the real Wendy Auth and Cloud integrations exist."""
import argparse
import json
import os
import sys
import urllib.parse

# Source-confirmed integration gaps, not switches an operator can assert away.
# Unblocking these gates requires a reviewed real integration/policy and live evidence.
BLOCKERS = {
    "WENDY_AUTH_SSO": "Stock OpenWebUI lacks Wendy's default DPoP flow. An Auth-owner-approved dedicated app client with explicit dpopBound=false and ES256 may be configuration-only after real login/refresh/UserInfo tests; no such policy is selected. Otherwise DPoP/signature compatibility work is needed. Required PAR must work. Cloud machine identity stays key-bound.",
    "WENDY_CLOUD_SERVICE_IDENTITY": "No scoped unattended service-certificate bootstrap/admission for Thor create_tunnel; CLI SA login is token-only. Never borrow a human operator's profile.",
    "WENDY_CLOUD_ENDPOINT_MTLS": "Generic app forwarding has no endpoint mTLS inside the relay; AAA 5.8's Companion exception does not cover OpenWebUI.",
}


def configuration_errors(env):
    errors = []
    for name in ["WEBUI_URL", "OPENID_PROVIDER_URL", "OPENID_REDIRECT_URI"]:
        parsed = urllib.parse.urlsplit(env.get(name, ""))
        if parsed.scheme != "https" or not parsed.hostname or parsed.username or parsed.password:
            errors.append(f"{name} must be the approved HTTPS URL")
    discovery = urllib.parse.urlsplit(env.get("OPENID_PROVIDER_URL", ""))
    if discovery.hostname != "auth.dev.wendy.sh" or not discovery.path.startswith("/realms/") or not discovery.path.endswith("/.well-known/openid-configuration") or discovery.path.startswith("/realms/system/"):
        errors.append("Select the approved tenant realm on auth.dev.wendy.sh for this Dev pilot")
    if env.get("OPENID_REDIRECT_URI") != env.get("WEBUI_URL", "").rstrip("/") + "/oauth/oidc/callback":
        errors.append("Register the exact WEBUI_URL/oauth/oidc/callback redirect")
    if not env.get("OAUTH_CLIENT_ID"):
        errors.append("OAUTH_CLIENT_ID must name the separately registered Wendy interactive client")
    if env.get("OAUTH_CLIENT_SECRET"):
        errors.append("Wendy's public PKCE client has no client secret")
    if env.get("OAUTH_TOKEN_ENDPOINT_AUTH_METHOD") != "none" or env.get("OAUTH_CODE_CHALLENGE_METHOD") != "S256":
        errors.append("Wendy requires token auth none with PKCE S256")
    if not {"openid", "email", "profile"} <= set(env.get("OAUTH_SCOPES", "").split()):
        errors.append("OAUTH_SCOPES must include openid email profile")
    for name in ["WEBUI_SECRET_KEY", "OPENAI_API_KEYS"]:
        if len(env.get(name, "")) < 32:
            errors.append(f"{name} must be supplied privately (at least 32 characters)")
    if not env.get("OPENAI_API_BASE_URLS"):
        errors.append("OPENAI_API_BASE_URLS must come from the real Cloud connector, never a LAN fallback")
    try:
        configs = json.loads(env.get("OPENAI_API_CONFIGS", ""))
        if set(configs) != {"0"} or configs["0"].get("model_ids") != ["qwen3-coder-30b-a3b-instruct"] or configs["0"].get("enable") is not True:
            errors.append("Configure exactly the pinned model on the single approved OpenAI connection")
    except (ValueError, TypeError, KeyError, AttributeError):
        errors.append("OPENAI_API_CONFIGS must specify the pinned model allowlist")
    if len(env.get("OPENAI_API_BASE_URLS", "").split(";")) != 1:
        errors.append("Exactly one Cloud model connection is allowed")
    for name, expected in {"WEBUI_AUTH": "true", "ENABLE_LOGIN_FORM": "false",
                           "ENABLE_PASSWORD_AUTH": "false", "ENABLE_SIGNUP": "false",
                           "ENABLE_DIRECT_CONNECTIONS": "false", "ENABLE_DIRECT_INTEGRATIONS": "false"}.items():
        if env.get(name, "").lower() != expected:
            errors.append(f"{name} must be {expected}")
    return errors


def readiness_failures():
    # No environment variable or user-supplied 'cloud=true' can turn these into proof.
    return dict(BLOCKERS)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--exec", action="store_true", dest="execute")
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    failures = readiness_failures()
    errors = configuration_errors(os.environ)
    print(json.dumps({"status": "blocked", "blockers": failures, "configuration_errors": errors}, indent=2), file=sys.stderr)
    # Deliberately no credential probe, login, LAN connection or fake connector.
    if failures or errors:
        return 2
    if args.execute:
        if not args.command:
            parser.error("--exec needs a command")
        os.execvp(args.command[0], args.command)
    return 0


if __name__ == "__main__":
    sys.exit(main())
