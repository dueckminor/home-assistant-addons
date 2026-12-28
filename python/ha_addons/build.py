import subprocess
import os
import sys
from typing import Optional
import argparse

root_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))


def get_components(component_selector: Optional[str] = None) -> list[str]:
    """Get the list of components to build."""
    all_components = ["gateway", "security", "mqtt-bridge", "alphaess"]
    if component_selector:
        if component_selector in all_components:
            return [component_selector]
        else:
            raise ValueError(f"Unknown component: {component_selector}")
    return all_components


def build_web(component_name: str, fast: bool = False) -> None:
    """Build the web frontend."""

    web_path = os.path.join(root_dir, "web", component_name)

    print(f"🌐 Building web frontend for '{component_name}'...", flush=True)
    print(f"   📂 Path: {web_path}", flush=True)

    if fast:
        dist_path = os.path.join(
            root_dir,
            "go",
            "embed",
            component_name.replace("-", "_") + "_dist",
            "dist",
            "index.html",
        )
        if os.path.isfile(dist_path):
            print(
                f"   ⚡ Fast build enabled and assets already exist at '{dist_path}', skipping build.",
                flush=True,
            )
            return

    print(f"   📦 Installing dependencies...", flush=True)
    subprocess.run(["npm", "install"], cwd=web_path, check=True)

    print(f"   🔨 Building production bundle...", flush=True)
    subprocess.run(["npm", "run", "build"], cwd=web_path, check=True)

    print(f"   ✅ Web frontend build complete!", flush=True)


def build_go(component_name: str, debug: bool = False) -> None:
    """Build the Go backend binaries for multiple architectures.

    Unless debug=True, the Go build tag "release" is set. Debug-only features
    (e.g. full request tracing) are compiled out of release builds.
    """

    go_file = os.path.join(
        root_dir, "go", "tools", component_name, f"{component_name}.go"
    )
    output_dir = os.path.join(root_dir, "addons", component_name)
    os.makedirs(output_dir, exist_ok=True)

    architectures = {
        "amd64": "linux/amd64",
        "arm64": "linux/arm64",
    }

    print(f"🔧 Building Go backend for '{component_name}'...", flush=True)
    print(f"   📂 Source: {go_file}", flush=True)
    print(f"   📂 Output: {output_dir}", flush=True)
    print(f"   🏷️  Debug build: {debug}", flush=True)

    build_cmd = ["go", "build"]
    if not debug:
        build_cmd += ["-tags", "release"]

    for arch, goos_goarch in architectures.items():
        output_file = os.path.join(output_dir, f"{component_name}-{arch}")
        env = os.environ.copy()
        env["CGO_ENABLED"] = "0"
        env["GOOS"], env["GOARCH"] = goos_goarch.split("/")

        print(f"   🏗️  Building for {arch} ({goos_goarch})...", flush=True)
        subprocess.run(build_cmd + ["-o", output_file, go_file], env=env, check=True)
        print(f"      ✓ {os.path.basename(output_file)}", flush=True)

    print(f"   ✅ Go backend build complete!", flush=True)


def prepare_local(component_name: str) -> None:
    """Generate local build configuration file."""

    gen_dir = os.path.join(root_dir, "gen", "addons", component_name)
    os.makedirs(gen_dir, exist_ok=True)

    build_yml_path = os.path.join(gen_dir, "build.yml")
    print(f"📝 Generating local build configuration at '{build_yml_path}'...")

    with open(build_yml_path, "w") as f:
        f.write(
            f"""# Local development build configuration
build_from:
  aarch64: "ghcr.io/hassio-addons/base:16.3.6"
  amd64: "ghcr.io/hassio-addons/base:16.3.6"
"""
        )
    print(f"   ✅ Local build configuration generated!")

    # copy all (but not build.yml) files from root_dir/addons/component_name to gen_dir
    src_dir = os.path.join(root_dir, "addons", component_name)
    print(f"📋 Copying addon files from '{src_dir}' to '{gen_dir}'...")
    for item in os.listdir(src_dir):
        if item == "build.yml":
            continue
        src_path = os.path.join(src_dir, item)
        dest_path = os.path.join(gen_dir, item)
        if os.path.isdir(src_path):
            subprocess.run(["cp", "-r", src_path, dest_path], check=True)
        else:
            subprocess.run(["cp", src_path, dest_path], check=True)

    # A local add-on must be built from the uploaded binaries. With an "image:"
    # key the Supervisor would pull the released image instead.
    config_path = os.path.join(gen_dir, "config.yaml")
    if os.path.isfile(config_path):
        with open(config_path) as f:
            lines = f.readlines()
        with open(config_path, "w") as f:
            f.writelines(line for line in lines if not line.startswith("image:"))
    print(f"   ✅ Addon files copied!")


def upload(component_name: str, homeassistant: str = "") -> None:
    """Upload built addon to Home Assistant instance."""

    if not homeassistant:
        homeassistant = "homeassistant.local"
        # check for gen/ha.txt
        ha_txt_path = os.path.join(root_dir, "gen", "ha.txt")
        if os.path.isfile(ha_txt_path):
            with open(ha_txt_path, "r") as f:
                homeassistant = f.read().strip()

    gen_dir = os.path.join(root_dir, "gen", "addons", component_name)

    print(
        f"🚀 Uploading '{component_name}' addon to Home Assistant at '{homeassistant}'..."
    )

    tar_process = subprocess.Popen(
        ["tar", "czf", "-", "."], cwd=gen_dir, stdout=subprocess.PIPE
    )

    component_install_dir = "/addons/dueckminor_" + component_name

    if homeassistant == "localhost":
        cmd = ["bash", "-c"]
        sudo = ""
    else:
        cmd = ["ssh", f"hassio@{homeassistant}"]
        sudo = "sudo "

    cmd.append(
        f"""
            {sudo}rm -rf {component_install_dir}/ &&
            {sudo}mkdir {component_install_dir} &&
            cd {component_install_dir} &&
            {sudo}tar xzvf - &&
            {sudo}chown -R root:root .
            """
    )

    subprocess.run(cmd, stdin=tar_process.stdout, check=True)
    tar_process.stdout.close()
    tar_process.wait()

    print(f"   ✅ Upload complete!")


def build(
    component_name: str,
    additional_web_components: list = [],
    fast: bool = False,
    debug: bool = False,
) -> None:
    """Build the addon components."""
    for web_component in additional_web_components:
        build_web(web_component, fast=fast)
    build_web(component_name, fast=fast)
    build_go(component_name, debug=debug)


def install(
    component_name: str,
    homeassistant: str = "",
    additional_web_components: list = [],
    debug: bool = False,
) -> None:
    """Build and upload the addon to Home Assistant instance."""
    for web_component in additional_web_components:
        build_web(web_component)
    build_web(component_name)
    build_go(component_name, debug=debug)
    prepare_local(component_name)
    upload(component_name, homeassistant)


def main():
    parser = argparse.ArgumentParser(
        description="Install addons with web embed assets."
    )
    parser.add_argument(
        "--fast", action="store_true", help="Skip building if assets already exist."
    )
    parser.add_argument(
        "--debug",
        action="store_true",
        help='Debug build: do not set the Go build tag "release" (enables debug-only features).',
    )
    parser.add_argument(
        "component",
        nargs="?",
        default=None,
        help="Component name to install (optional)",
    )
    args = parser.parse_args()

    component_names = get_components(args.component)

    for component_name in component_names:
        additional_web_components = []
        if component_name == "gateway":
            additional_web_components = ["auth"]
        build(
            component_name,
            additional_web_components=additional_web_components,
            fast=args.fast,
            debug=args.debug,
        )


if __name__ == "__main__":
    try:
        main()
    except subprocess.CalledProcessError as e:
        print(f"\n❌ Build failed with exit code {e.returncode}", file=sys.stderr)
        sys.exit(e.returncode)
