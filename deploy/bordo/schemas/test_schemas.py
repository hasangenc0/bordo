"""Schema tests against the real varlock with a stub provider. See test.sh.

The real schemas call the Infisical plugin. Here each infisical("NAME", "/path") call is replaced by
a command that prints a fake value, and the @plugin/@initInfisical lines are dropped, so the plugin is
never loaded. What is verified: the schemas parse, every item resolves, the bootstrap secret is
removed from the child's environment, required/optional and type rules are enforced, and the
variable names the services read are the ones the schemas export. What is NOT verified here: that
the plugin fetches the right secret (needs a live Infisical).
"""
import os
import re
import subprocess
import sys
import tempfile

VARLOCK, HERE = sys.argv[1], sys.argv[2]

# secret name -> good value
GOOD = {
    "BORDO_INTERNAL_TOKEN": "i" * 40,
    "BORDO_AGENT_TOKEN": "a" * 40,
    "BORDO_CONSOLE_PASSWORD": "console-password-123",
    "ANTHROPIC_API_KEY": "sk-ant-api-test-key",
    "DEEPSEEK_API_KEY": "sk-deepseek-test",
    "CLOUDFLARE_TUNNEL_TOKEN": "t" * 48,
    "BORDO_SUPERVISOR_TOKEN": "s" * 40,
}
# service -> expected child env: item name -> secret name
EXPECT = {
    "bordod": {"BORDO_AUTH_TOKEN": "BORDO_INTERNAL_TOKEN"},
    "agent": {
        "BORDO_TOKEN": "BORDO_INTERNAL_TOKEN",
        "BORDO_AGENT_TOKEN": "BORDO_AGENT_TOKEN",
        "ANTHROPIC_API_KEY": "ANTHROPIC_API_KEY",
        "DEEPSEEK_API_KEY": "DEEPSEEK_API_KEY",
        "BORDO_SUPERVISOR_TOKEN": "BORDO_SUPERVISOR_TOKEN",
    },
    "console": {"BORDO_AGENT_TOKEN": "BORDO_AGENT_TOKEN", "BORDO_CONSOLE_PASSWORD": "BORDO_CONSOLE_PASSWORD"},
    "cloudflared": {"TUNNEL_TOKEN": "CLOUDFLARE_TUNNEL_TOKEN"},
    "supervisor": {"BORDO_SUPERVISOR_TOKEN": "BORDO_SUPERVISOR_TOKEN"},
}
# Optional for the service that lists them. (The supervisor itself requires its token.)
OPTIONAL_BY_SERVICE = {"agent": {"ANTHROPIC_API_KEY", "DEEPSEEK_API_KEY", "BORDO_SUPERVISOR_TOKEN"}}
# The plugin reads infisical(a, b) with a static first argument as (instanceId, secretName), so a name plus
# a folder needs the 3-argument form infisical("_default", name, path). "_default" is the instance that
# @initInfisical creates when it has no id.
CALL = re.compile(r'infisical\(\s*"_default"\s*,\s*"([A-Z_]+)"\s*,\s*"(/[a-z]+)"(?:\s*,\s*allowMissing=true)?\s*\)')


def positional_args(line):
    """The positional arguments of each infisical(...) call on a line (named x=y arguments are not counted)."""
    out = []
    for m in re.finditer(r'infisical\(([^()]*)\)', line):
        parts = [a.strip() for a in m.group(1).split(",") if a.strip()]
        out.append([a for a in parts if not re.match(r'^[A-Za-z]+=', a)])
    return out

failures = []
passes = 0


def check(ok, what):
    global passes
    if ok:
        passes += 1
    else:
        failures.append(what)
        print("FAIL:", what, file=sys.stderr)


def stub(schema_text, secret_file, values):
    text = "\n".join(l for l in schema_text.split("\n") if not l.startswith("# @plugin(") and not l.startswith("# @initInfisical("))
    text = text.replace("/run/secrets/infisical_client_secret", secret_file)

    def repl(m):
        v = values.get(m.group(1), "")
        return "exec(`printf '%s' '" + v + "'`)"

    return CALL.sub(repl, text)


def run(schema_text, values, secret=b"bootstrap-secret-value\n", dump=None):
    """Runs a child under varlock with the stubbed schema. Returns (exit code, env dump or None)."""
    with tempfile.TemporaryDirectory() as d:
        sf = os.path.join(d, "secret")
        if secret is not None:
            with open(sf, "wb") as f:
                f.write(secret)
        sp = os.path.join(d, ".env.schema")
        with open(sp, "w") as f:
            f.write(stub(schema_text, sf, values))
        out = os.path.join(d, "env.out")
        child = "env > " + out
        p = subprocess.run([VARLOCK, "run", "-p", sp, "--", "sh", "-c", child], cwd=d, capture_output=True, text=True,
                           env={"PATH": os.environ["PATH"], "HOME": d, "XDG_CONFIG_HOME": os.path.join(d, "cfg")})
        env = None
        if os.path.exists(out):
            env = dict(l.split("=", 1) for l in open(out).read().split("\n") if "=" in l)
        return p.returncode, env, p.stdout + p.stderr


for svc, expect in EXPECT.items():
    text = open(os.path.join(HERE, svc + ".env.schema")).read()
    check("infisical(" in text and "# @plugin(@varlock/infisical-plugin@2.1.3)" in text, f"{svc}: plugin pinned to 2.1.3")
    check(text.count("__PROJECT_ID__") == 1 and "clientSecret=$INFISICAL_CLIENT_SECRET" in text, f"{svc}: init line has placeholders and reads the internal secret")
    items = [l for l in text.split("\n") if l and not l.startswith("#") and "=" in l]
    check(all(l.split("=", 1)[1].startswith(("infisical(", "fallback(infisical(", "exec(`")) for l in items), f"{svc}: every item takes its value from Infisical or the secret file, never a literal")
    # every infisical() call must match the pattern the stub (and our tests) understand
    calls = [l for l in items if "infisical(" in l]
    check(len(calls) == sum(1 for l in calls if CALL.search(l)) and calls, f"{svc}: every infisical() call is name + path")
    # Regression guard for a real bug: with 2 positional arguments the plugin treats the first as an INSTANCE ID.
    for l in calls:
        for args in positional_args(l):
            check(len(args) == 3 and args[0] == '"_default"', f"{svc}: infisical() needs (\"_default\", name, path), got {args}")

    code, env, out = run(text, GOOD)
    check(code == 0, f"{svc}: loads and runs with good values ({out.strip()[:300]})")
    if env is None:
        continue
    for item, secret in expect.items():
        check(env.get(item) == GOOD[secret], f"{svc}: {item} carries {secret}")
    check("INFISICAL_CLIENT_SECRET" not in env, f"{svc}: the bootstrap secret is not in the child environment")
    check(not any("bootstrap-secret-value" in v for v in env.values()), f"{svc}: the bootstrap secret value is not in any variable")
    check("PATH" in env, f"{svc}: ambient environment (PATH) is passed through")

    # a trailing newline in the secret file is tolerated, and the secret is cleaned of it
    code, _, out = run(text, GOOD, secret=b"bootstrap-secret-value\r\n")
    check(code == 0, f"{svc}: CRLF secret file ok ({out.strip()[:200]})")
    # the credential file is required and non-trivial
    code, _, _ = run(text, GOOD, secret=None)
    check(code != 0, f"{svc}: missing secret file fails")
    code, _, _ = run(text, GOOD, secret=b"x")
    check(code != 0, f"{svc}: a too-short bootstrap secret fails")

    for item, secret in expect.items():
        bad = dict(GOOD)
        bad[secret] = ""
        code, _, _ = run(text, bad)
        if item in OPTIONAL_BY_SERVICE.get(svc, set()):
            check(code == 0, f"{svc}: optional {item} may be absent")
        else:
            check(code != 0, f"{svc}: required {item} blank is rejected")
        if item.endswith("TOKEN") and item not in OPTIONAL_BY_SERVICE.get(svc, set()) and item != "TUNNEL_TOKEN":
            short = dict(GOOD)
            short[secret] = "short-token"
            code, _, _ = run(text, short)
            check(code != 0, f"{svc}: {item} shorter than 32 is rejected")

    if svc == "supervisor":
        check("docker" not in text.lower().replace("docker socket", "").replace("docker compose", ""), "supervisor: the schema asks for nothing about Docker")
        check(text.count("infisical(") == 1, "supervisor: it fetches exactly one secret")
    if svc == "agent":
        short = dict(GOOD)
        short["BORDO_SUPERVISOR_TOKEN"] = "too-short"
        code, _, _ = run(text, short)
        check(code != 0, "agent: a supervisor token shorter than 32 characters is rejected even though it is optional")
    if svc == "console":
        short = dict(GOOD)
        short["BORDO_CONSOLE_PASSWORD"] = "elevenchars"
        code, _, _ = run(text, short)
        check(code != 0, "console: a password under 12 characters is rejected")
    if svc == "agent":
        bad = dict(GOOD)
        bad["ANTHROPIC_API_KEY"] = "not-an-anthropic-key"
        code, _, _ = run(text, bad)
        check(code != 0, "agent: an ANTHROPIC_API_KEY without the sk-ant- prefix is rejected")
        # the documented extra-secret example, uncommented, becomes a required, sensitive item
        extra = text.replace('#   GITHUB_MCP_TOKEN=', 'GITHUB_MCP_TOKEN=')
        check(extra != text, "agent: the schema carries the add-a-secret example")
        code, env, out = run(extra, dict(GOOD, GITHUB_MCP_TOKEN="gh-token-value"))
        check(code == 0 and env and env.get("GITHUB_MCP_TOKEN") == "gh-token-value", f"agent: the documented example works once uncommented ({out.strip()[:200]})")
        code, _, _ = run(extra, GOOD)
        check(code != 0, "agent: the example secret is required once added")

print(f"schema tests: {passes} passed, {len(failures)} failed")
sys.exit(1 if failures else 0)
