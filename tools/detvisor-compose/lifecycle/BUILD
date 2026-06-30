load("//tools:defs.bzl", "go_library")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "lifecycle",
    srcs = [
        "lifecycle.go",
        "verify_run.go",
    ],
    visibility = ["//tools/detvisor-compose:__subpackages__"],
    deps = [
        "//tools/detvisor-compose/bundle",
        "//tools/detvisor-compose/driver",
        "//tools/detvisor-compose/spec",
        "//tools/detvisor-compose/verify",
    ],
)
