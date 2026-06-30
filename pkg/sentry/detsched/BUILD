load("//tools:defs.bzl", "go_library", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

go_library(
    name = "detsched",
    srcs = [
        "doc.go",
        "detsched.go",
        "prng.go",
    ],
    visibility = ["//pkg/sentry:internal"],
    deps = [
        "//pkg/sync",
    ],
)

go_test(
    name = "detsched_test",
    size = "small",
    srcs = ["detsched_test.go"],
    library = ":detsched",
)
