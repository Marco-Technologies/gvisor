load("//tools:defs.bzl", "go_test")

package(
    default_applicable_licenses = ["//:license"],
    licenses = ["notice"],
)

# e2e_test is an intentionally inert test target: it skips unconditionally
# unless DETVISOR_E2E_PRIVILEGED=1 is set in the environment.  The "manual"
# tag keeps it out of wildcard runs ("bazel test //...") so normal CI is not
# broken by the privileged-runsc requirement.  Run it explicitly with:
#
#   DETVISOR_E2E_PRIVILEGED=1 bazel test //tools/detvisor-compose/e2e:e2e_test
#
# See e2e/determinism_test.go and e2e/determinism_test.sh for details.
go_test(
    name = "e2e_test",
    size = "large",
    srcs = ["determinism_test.go"],
    data = [
        "determinism_test.sh",
        "//tools/detvisor-compose/examples:net-echo.json",
    ],
    tags = ["manual"],
)
