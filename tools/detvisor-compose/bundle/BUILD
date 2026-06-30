load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "bundle",
    srcs = ["bundle.go"],
    visibility = ["//tools/detvisor-compose:__subpackages__"],
    deps = ["//tools/detvisor-compose/spec"],
)

go_test(
    name = "bundle_test",
    size = "small",
    srcs = ["bundle_test.go"],
    library = ":bundle",
    deps = ["//tools/detvisor-compose/spec"],
)
