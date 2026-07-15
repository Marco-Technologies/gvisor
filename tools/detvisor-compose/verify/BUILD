load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "verify",
    srcs = ["verify.go"],
    visibility = ["//tools/detvisor-compose:__subpackages__"],
)

go_test(
    name = "verify_test",
    size = "small",
    srcs = ["verify_test.go"],
    library = ":verify",
)
