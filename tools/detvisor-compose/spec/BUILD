load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "spec",
    srcs = [
        "spec.go",
        "topo.go",
    ],
    visibility = ["//tools/detvisor-compose:__subpackages__"],
)

go_test(
    name = "spec_test",
    size = "small",
    srcs = ["topo_test.go"],
    library = ":spec",
)
