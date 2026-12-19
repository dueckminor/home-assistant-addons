#!/usr/bin/env python3

import argparse

from ha_addons.build import install


def main():
    parser = argparse.ArgumentParser(
        description="Install addons with web embed assets."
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

    component_names = ["gateway", "security", "mqtt-bridge", "alphaess"]
    if args.component:
        component_names = [args.component]

    for component_name in component_names:
        additional_web_components = []
        if component_name == "gateway":
            additional_web_components = ["auth"]
        install(
            component_name,
            additional_web_components=additional_web_components,
            debug=args.debug,
        )


if __name__ == "__main__":
    main()
