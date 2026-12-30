"""Build the separate test driver from pinned Prometheus sources outside the checkout."""
import hashlib
import json
import os
import subprocess
from pathlib import Path


def checked(path, expected):
    data = path.read_bytes()
    if hashlib.sha256(data).hexdigest() != expected:
        raise ValueError(f"unexpected source: {path}")
    return data.decode()


def build():
    os.environ.update(GOENV="off", GOWORK="off", GOTOOLCHAIN="go1.27.5", GOFLAGS="",
                      CGO_ENABLED="0", GOOS="linux", GOARCH="amd64", GOAMD64="v1")
    if subprocess.check_output(["go", "env", "GOVERSION"], text=True).strip() != "go1.27.5":
        raise RuntimeError("expected Go 1.27.5")
    module = json.loads(subprocess.check_output(
        ["go", "mod", "download", "-json", "github.com/prometheus/prometheus@v0.317.0"]))
    if module["Sum"] != "h1:UAookqhtgQdVoqOO7/wb3a5Cat/ddeESV1TNSgoEEA4=":
        raise ValueError("unexpected Prometheus module")
    root = Path(module["Dir"])
    src = root / "cmd/promtool"
    driver = checked(src / "unittest.go", "627aac699901da6315de6734da62d7c8d19fbd492d493a14406fd8526890ebf7")
    query = checked(src / "query.go", "bc8ea418a61a21de6638cea5e441ced36a17b04fc6d61b993c71e327deaf1da5")
    dispatch = Path(__file__).with_name("server_query.go.txt").read_text() + "\n"
    for before, after in [
        ("import (", 'import (\n"net";"net/http";"net/url";"github.com/prometheus/prometheus/config";'
                     '"github.com/prometheus/prometheus/storage/remote"\n'),
        ("QueryFunc:    rules.EngineQueryFunc(suite.QueryEngine(), suite.Storage()),", "QueryFunc: serverQuery,"),
        ("suite.SubqueryInterval = evalInterval", "suite.SubqueryInterval = evalInterval\n" + dispatch),
        ("got, err := query(suite.Context(), testCase.Expr, mint.Add(time.Duration(testCase.EvalTime)),\n"
         "\t\t\tsuite.QueryEngine(), suite.Queryable())",
         "got, err := run(suite.Context(), testCase.Expr, mint.Add(time.Duration(testCase.EvalTime)), true)"),
    ]:
        if driver.count(before) != 1:
            raise ValueError("test driver source changed")
        driver = driver.replace(before, after)
    driver += "func parseTime(" + query.split("func parseTime(")[1].split("\n}")[0] + "\n}\n"
    driver += """
const successExitCode = 0
const failureExitCode = 1
func main() {
    if len(os.Args) != 4 || os.Args[1] != "test" || os.Args[2] != "rules" { os.Exit(2) }
    opts := promqltest.LazyLoaderOpts{EnableAtModifier: true, EnableNegativeOffset: true}
    os.Exit(RulesUnitTest(opts, parser.NewParser(parser.Options{}), nil, false, false, false, os.Args[3]))
}
"""
    source = Path("driver.go").resolve()
    source.write_text(driver)
    subprocess.run(["go", "build", "-mod=readonly", "-buildvcs=false", "-trimpath", "-p", "2",
                    "-o", Path("server-test").resolve(), source], cwd=root, check=True)


if __name__ == "__main__":
    build()
