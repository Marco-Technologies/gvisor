load("//tools:defs.bzl", "go_binary")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_binary(
    name = "detvisor-compose",
    srcs = ["main.go"],
    pure = True,
    visibility = ["//:sandbox"],
    deps = ["//tools/detvisor-compose/lifecycle"],
)
