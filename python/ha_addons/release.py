#!/usr/bin/env python3
"""
Release a new version of an add-on.

Steps:
  1. check the repository (clean, on main, in sync with origin)
  2. bump "version:" in addons/<addon>/config.yaml on a release branch
  3. push the branch and open a pull request (auto-merge if possible)
  4. wait until the pull request is merged
  5. run the "Build and Release" workflow on main and wait for it
  6. check that the image tag exists on ghcr.io
  7. check that the "stable" branch (the add-on store) has the new version

Home Assistant follows the "stable" branch, which the workflow only updates
after the images are published.

The Supervisor pulls the image "<image>:<version>" using the version from
config.yaml, so the version bump and the published image belong together.
"""

import argparse
import json
import os
import re
import shlex
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timedelta, timezone
from typing import Optional

root_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))

WORKFLOW = "release.yml"
VERSION_RE = re.compile(r'^(version:\s*)"?(\d+)\.(\d+)\.(\d+)"?\s*$', re.MULTILINE)
IMAGE_RE = re.compile(r'^image:\s*"?([^"\s]+)"?\s*$', re.MULTILINE)


class ReleaseError(Exception):
    pass


# --------------------------------------------------------------------------
# pure helpers
# --------------------------------------------------------------------------


def list_addons() -> list[str]:
    addons_dir = os.path.join(root_dir, "addons")
    return sorted(
        d
        for d in os.listdir(addons_dir)
        if os.path.isfile(os.path.join(addons_dir, d, "config.yaml"))
    )


def config_path(addon: str) -> str:
    return os.path.join(root_dir, "addons", addon, "config.yaml")


def read_version(text: str) -> tuple[int, int, int]:
    m = VERSION_RE.search(text)
    if not m:
        raise ReleaseError('no semantic "version:" (x.y.z) found in config.yaml')
    return int(m.group(2)), int(m.group(3)), int(m.group(4))


def bump_version(current: tuple[int, int, int], what: str) -> str:
    if re.fullmatch(r"\d+\.\d+\.\d+", what):
        return what
    major, minor, patch = current
    if what == "major":
        return f"{major + 1}.0.0"
    if what == "minor":
        return f"{major}.{minor + 1}.0"
    if what == "patch":
        return f"{major}.{minor}.{patch + 1}"
    raise ReleaseError(f"invalid version '{what}' (use patch, minor, major or x.y.z)")


def set_version(text: str, version: str) -> str:
    new_text, n = VERSION_RE.subn(lambda m: f'{m.group(1)}"{version}"', text, count=1)
    if n != 1:
        raise ReleaseError('could not update "version:" in config.yaml')
    return new_text


def read_image(text: str) -> str:
    m = IMAGE_RE.search(text)
    if not m:
        raise ReleaseError('no "image:" found in config.yaml')
    return m.group(1)


# --------------------------------------------------------------------------
# command helpers
# --------------------------------------------------------------------------


class Runner:
    def __init__(self, dry_run: bool):
        self.dry_run = dry_run
        # extra environment for all commands, e.g. GH_TOKEN (never printed)
        self.env: dict[str, str] = {}

    def _env(self) -> dict[str, str]:
        return {**os.environ, **self.env}

    def read(self, *cmd: str) -> str:
        """Run a read-only command (also in dry-run mode) and return stdout."""
        result = subprocess.run(
            cmd, cwd=root_dir, check=False, capture_output=True, text=True,
            env=self._env(),
        )  # fmt: skip
        if result.returncode != 0:
            raise ReleaseError(
                f"'{' '.join(cmd)}' failed:\n{result.stderr.strip() or result.stdout.strip()}"
            )
        return result.stdout.strip()

    def do(self, *cmd: str, check: bool = True) -> Optional[int]:
        """Run a command that changes something (skipped in dry-run mode)."""
        print(f"   $ {shlex.join(cmd)}", flush=True)
        if self.dry_run:
            return 0
        result = subprocess.run(cmd, cwd=root_dir, check=False, env=self._env())
        if check and result.returncode != 0:
            raise ReleaseError(f"'{' '.join(cmd)}' failed (exit {result.returncode})")
        return result.returncode


def step(msg: str) -> None:
    print(f"\n▶ {msg}", flush=True)


# --------------------------------------------------------------------------
# ghcr.io
# --------------------------------------------------------------------------


def image_exists(image: str, version: str) -> Optional[bool]:
    """Check anonymously whether image:version exists. None if it can't be told."""
    m = re.fullmatch(r"ghcr\.io/(.+)", image)
    if not m:
        return None
    repo = m.group(1)
    try:
        token_url = "https://ghcr.io/token?" + urllib.parse.urlencode(
            {"scope": f"repository:{repo}:pull"}
        )
        with urllib.request.urlopen(token_url, timeout=20) as resp:
            token = json.load(resp).get("token", "")
        req = urllib.request.Request(
            f"https://ghcr.io/v2/{repo}/manifests/{version}",
            method="HEAD",
            headers={
                "Authorization": f"Bearer {token}",
                "Accept": ", ".join(
                    [
                        "application/vnd.oci.image.index.v1+json",
                        "application/vnd.docker.distribution.manifest.list.v2+json",
                        "application/vnd.oci.image.manifest.v1+json",
                        "application/vnd.docker.distribution.manifest.v2+json",
                    ]
                ),
            },
        )
        with urllib.request.urlopen(req, timeout=20):
            return True
    except urllib.error.HTTPError as e:
        return False if e.code == 404 else None
    except (urllib.error.URLError, TimeoutError, ValueError):
        return None


# --------------------------------------------------------------------------
# steps
# --------------------------------------------------------------------------


def git_host(remote_url: str) -> Optional[str]:
    """Host name of a git remote URL (https://host/... or git@host:...)."""
    m = re.match(r"(?:[a-z+]+://)?(?:[^@/]+@)?([^/:]+)[:/]", remote_url)
    return m.group(1) if m else None


def gh_logged_in(run: Runner, host: str) -> bool:
    """Whether 'gh' can use the API of the host (a real call: 'gh auth status'
    also fails because of unrelated, stale accounts)."""
    result = subprocess.run(
        ["gh", "api", "--hostname", host, "user", "--jq", ".login"],
        cwd=root_dir, capture_output=True, text=True, env=run._env(),
    )  # fmt: skip
    return result.returncode == 0


def git_credential_token(host: str) -> Optional[str]:
    """Ask the git credential helper (e.g. Git Credential Manager) for a token."""
    env = {**os.environ, "GIT_TERMINAL_PROMPT": "0", "GCM_INTERACTIVE": "never"}
    result = subprocess.run(
        ["git", "credential", "fill"],
        input=f"protocol=https\nhost={host}\n\n",
        cwd=root_dir, capture_output=True, text=True, env=env, timeout=30,
    )  # fmt: skip
    if result.returncode != 0:
        return None
    for line in result.stdout.splitlines():
        if line.startswith("password=") and len(line) > len("password="):
            return line[len("password="):]
    return None


def ensure_gh_login(run: Runner, host: str) -> None:
    """Make sure 'gh' can talk to the host.

    If 'gh' isn't logged in, fall back to the token of the git credential helper.
    It is only passed to the gh commands of this run (via the environment) and
    never printed or stored.
    """
    if gh_logged_in(run, host):
        return
    login_hint = f"gh auth login -h {host}"
    try:
        token = git_credential_token(host)
    except (subprocess.TimeoutExpired, OSError):
        token = None
    if token:
        run.env["GH_TOKEN" if host == "github.com" else "GH_ENTERPRISE_TOKEN"] = token
        if gh_logged_in(run, host):
            print(
                f"   ℹ️  'gh' is not logged in to {host}, using the token of the git "
                "credential helper for this run (not saved)"
            )
            return
        run.env.pop("GH_TOKEN", None)
        run.env.pop("GH_ENTERPRISE_TOKEN", None)
    raise ReleaseError(
        f"'gh' is not logged in to {host} and the git credential helper has no "
        f"usable token. Run: {login_hint}"
    )


def check_repository(run: Runner, resume: bool = False) -> None:
    step("Checking the repository")
    for tool in ("git", "gh"):
        if subprocess.run(["which", tool], capture_output=True).returncode != 0:
            raise ReleaseError(f"'{tool}' is required but was not found")
    host = git_host(run.read("git", "remote", "get-url", "origin"))
    if host:
        # Check now: failing after the release branch was pushed is annoying.
        ensure_gh_login(run, host)
    if run.read("git", "status", "--porcelain"):
        if not resume:
            raise ReleaseError("the working tree is not clean, commit or stash first")
        # resume only fast-forwards main and starts the workflow, it doesn't
        # commit anything: local changes stay untouched
        print("   ℹ️  the working tree has uncommitted changes, they are left alone")
    branch = run.read("git", "branch", "--show-current")
    if branch != "main":
        raise ReleaseError(f"releases are made from 'main' (current branch: '{branch}')")
    run.read("git", "fetch", "origin", "main")
    local = run.read("git", "rev-parse", "HEAD")
    remote = run.read("git", "rev-parse", "origin/main")
    if local != remote and resume:
        # continuing after the pull request was merged: catch up with it
        sync_main(run)
    elif local != remote:
        raise ReleaseError(
            "local 'main' differs from 'origin/main', run 'git pull --ff-only' "
            "(or push your commits through a pull request) first"
        )
    print("   ✅ clean, on main, in sync with origin/main")


def create_release_pr(run: Runner, addon: str, version: str) -> str:
    branch = f"release/{addon}-{version}"
    step(f"Creating the release branch '{branch}'")
    if run.read("git", "branch", "--list", branch):
        raise ReleaseError(f"branch '{branch}' already exists locally")
    if run.read("git", "ls-remote", "--heads", "origin", branch):
        raise ReleaseError(f"branch '{branch}' already exists on origin")
    run.do("git", "checkout", "-b", branch)

    path = config_path(addon)
    with open(path) as f:
        text = f.read()
    if not run.dry_run:
        with open(path, "w") as f:
            f.write(set_version(text, version))
    run.do("git", "add", path)
    run.do("git", "commit", "-m", f"Release {addon} {version}")
    run.do("git", "push", "-u", "origin", branch)

    step("Opening the pull request")
    title = f"Release {addon} {version}"
    body = (
        f"Bump `{addon}` to {version}.\n\n"
        f"After merging, the **Build and Release** workflow publishes the image "
        f"for version {version}."
    )
    run.do(
        "gh", "pr", "create",
        "--base", "main", "--head", branch,
        "--title", title, "--body", body,
    )  # fmt: skip
    if run.dry_run:
        return branch

    # Try auto-merge; if the repository doesn't allow it, the PR has to be
    # merged by hand and we just wait for that.
    rc = run.do("gh", "pr", "merge", branch, "--squash", "--auto", check=False)
    if rc != 0:
        print("   ⚠️  auto-merge not available, please merge the pull request manually")
    return branch


def wait_for_merge(run: Runner, branch: str, timeout_min: int) -> None:
    step("Waiting until the pull request is merged")
    if run.dry_run:
        print("   (dry-run: skipped)")
        return
    deadline = time.time() + timeout_min * 60
    last_url = run.read("gh", "pr", "view", branch, "--json", "url", "-q", ".url")
    print(f"   {last_url}", flush=True)
    while time.time() < deadline:
        state = run.read("gh", "pr", "view", branch, "--json", "state", "-q", ".state")
        if state == "MERGED":
            print("   ✅ merged")
            return
        if state == "CLOSED":
            raise ReleaseError("the pull request was closed without merging")
        time.sleep(15)
    raise ReleaseError(
        f"the pull request was not merged within {timeout_min} minutes "
        "(run the release workflow manually once it is merged)"
    )


def sync_main(run: Runner) -> None:
    """Fast-forward the local main to origin/main (no 'git pull': it depends on
    the user's pull.rebase setting)."""
    run.do("git", "fetch", "origin", "main")
    run.do("git", "merge", "--ff-only", "origin/main")


def update_main(run: Runner, branch: Optional[str]) -> None:
    step("Updating local main")
    run.do("git", "checkout", "main")
    sync_main(run)
    if branch:
        run.do("git", "branch", "-D", branch, check=False)


def run_workflow(run: Runner, watch: bool) -> None:
    step("Running the 'Build and Release' workflow on main")
    started = datetime.now(timezone.utc) - timedelta(seconds=30)
    run.do("gh", "workflow", "run", WORKFLOW, "--ref", "main")
    if run.dry_run or not watch:
        return

    run_id = None
    for _ in range(30):
        time.sleep(5)
        out = run.read(
            "gh", "run", "list", "--workflow", WORKFLOW, "--branch", "main",
            "--event", "workflow_dispatch", "--limit", "5",
            "--json", "databaseId,createdAt",
        )  # fmt: skip
        for item in json.loads(out or "[]"):
            created = datetime.fromisoformat(item["createdAt"].replace("Z", "+00:00"))
            if created >= started:
                run_id = item["databaseId"]
                break
        if run_id:
            break
    if not run_id:
        raise ReleaseError("could not find the started workflow run")
    print(f"   run {run_id}, waiting for it to finish...", flush=True)
    run.do("gh", "run", "watch", str(run_id), "--exit-status", "--interval", "15")


def verify_image(image: str, version: str, dry_run: bool) -> None:
    step(f"Checking {image}:{version}")
    if dry_run:
        print("   (dry-run: skipped)")
        return
    exists = image_exists(image, version)
    if exists:
        print("   ✅ image is published")
    elif exists is None:
        print("   ⚠️  could not check the image (private package or no network)")
    else:
        raise ReleaseError(
            f"{image}:{version} was not found; check the workflow run "
            "(an already existing version is skipped by the workflow)"
        )


def verify_store(run: Runner, addon: str, version: str, dry_run: bool) -> None:
    step("Checking the 'stable' branch (add-on store)")
    if dry_run:
        print("   (dry-run: skipped)")
        return
    remote = run.read("git", "remote", "get-url", "origin")
    m = re.search(r"github\.com[:/]([^/]+)/([^/]+?)(?:\.git)?$", remote)
    if not m:
        print("   ⚠️  could not determine the GitHub repository, skipped")
        return
    url = (
        f"https://api.github.com/repos/{m.group(1)}/{m.group(2)}"
        f"/contents/addons/{addon}/config.yaml?ref=stable"
    )
    req = urllib.request.Request(
        url, headers={"Accept": "application/vnd.github.raw+json"}
    )
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            text = resp.read().decode()
        found = ".".join(map(str, read_version(text)))
    except (urllib.error.URLError, TimeoutError, ReleaseError) as e:
        print(f"   ⚠️  could not check the stable branch: {e}")
        return
    if found == version:
        print(f"   ✅ stable has {addon} {version}")
    else:
        print(
            f"   ⚠️  stable has {addon} {found}, not {version}. The workflow only "
            "updates it when the run was made from the head of main."
        )


def main() -> int:
    parser = argparse.ArgumentParser(
        description="Release a new version of an add-on (bump version, PR, publish image)."
    )
    parser.add_argument("addon", nargs="?", help="add-on to release: " + ", ".join(list_addons()))
    parser.add_argument(
        "version",
        nargs="?",
        default="patch",
        help="patch (default), minor, major or an explicit x.y.z",
    )
    parser.add_argument(
        "--dry-run", action="store_true", help="only show what would be done"
    )
    parser.add_argument(
        "--resume",
        action="store_true",
        help="continue an interrupted release after its pull request was merged: "
        "publish the version that main already has (no version argument needed)",
    )
    parser.add_argument(
        "--no-wait",
        action="store_true",
        help="do not wait for the workflow run to finish",
    )
    parser.add_argument(
        "--merge-timeout",
        type=int,
        default=60,
        metavar="MINUTES",
        help="how long to wait for the pull request to be merged (default: 60)",
    )
    args = parser.parse_args()

    addons = list_addons()
    if args.addon not in addons:
        parser.error(f"addon must be one of: {', '.join(addons)}")

    run = Runner(args.dry_run)
    try:
        check_repository(run, resume=args.resume)

        if args.resume:
            # what main has (also in dry-run mode, where main isn't fast-forwarded)
            text = run.read("git", "show", f"origin/main:addons/{args.addon}/config.yaml")
        else:
            with open(config_path(args.addon)) as f:
                text = f.read()
        current = read_version(text)
        image = read_image(text)
        if args.resume:
            version = ".".join(map(str, current))
            print(f"\n📦 {args.addon}: publishing {version} ({image})", flush=True)
        else:
            version = bump_version(current, args.version)
            print(
                f"\n📦 {args.addon}: {'.'.join(map(str, current))} → {version} ({image})",
                flush=True,
            )
            if tuple(map(int, version.split("."))) <= current:
                raise ReleaseError(f"{version} is not newer than the current version")
        if image_exists(image, version):
            raise ReleaseError(f"{image}:{version} is already published")
        if args.dry_run:
            print("\n(dry-run: nothing will be changed)")

        if not args.resume:
            branch = create_release_pr(run, args.addon, version)
            wait_for_merge(run, branch, args.merge_timeout)
            update_main(run, branch)
        run_workflow(run, watch=not args.no_wait)
        if not args.no_wait:
            verify_image(image, version, args.dry_run)
            verify_store(run, args.addon, version, args.dry_run)
    except ReleaseError as e:
        print(f"\n❌ {e}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("\ninterrupted", file=sys.stderr)
        return 130

    if args.dry_run:
        print("\n(dry-run finished, nothing was changed)")
        return 0
    print(
        f"\n🎉 {args.addon} {version} released. In Home Assistant: Add-on store → ⋮ → "
        "Check for updates, then update the add-on."
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
