//! Contract test: every runner-executed example in `specs/agent-rpc/tools/*.json` is
//! run against a real `RunnerEngine` under its canonical name and must produce the
//! declared status, output and file effects. The Go side runs the same examples
//! against the built binary (`e2e/contract_test.go`).

use serde_json::{json, Value};
use std::path::{Path, PathBuf};
use tempfile::TempDir;
use vcoder_protocol::{SandboxPolicy, ToolExecuteParams, ToolExecuteResult, ToolStatus};
use vcoder_runner::RunnerEngine;

fn catalog() -> Vec<Value> {
    let dir = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../../specs/agent-rpc/tools");
    let mut entries: Vec<PathBuf> = std::fs::read_dir(&dir)
        .expect("read specs/agent-rpc/tools")
        .map(|e| e.unwrap().path())
        .filter(|p| p.extension().and_then(|e| e.to_str()) == Some("json"))
        .collect();
    entries.sort();
    entries
        .iter()
        .map(|p| serde_json::from_str(&std::fs::read_to_string(p).unwrap()).unwrap())
        .collect()
}

fn call(engine: &RunnerEngine, tool: &str, id: &str, args: Value) -> ToolExecuteResult {
    engine.execute_tool(
        ToolExecuteParams {
            execution_id: id.into(),
            idempotency_key: String::new(),
            session_id: "contract".into(),
            turn_id: "t1".into(),
            tool_name: tool.into(),
            arguments: args,
            timeout_ms: 10_000,
            sandbox_policy: SandboxPolicy::default(),
        },
        |_| {},
    )
}

fn status_str(s: ToolStatus) -> &'static str {
    match s {
        ToolStatus::Ok => "ok",
        ToolStatus::Error => "error",
        ToolStatus::Denied => "denied",
        ToolStatus::Cancelled => "cancelled",
    }
}

fn check(name: &str, ws: &Path, expect: &Value, res: &ToolExecuteResult) {
    assert_eq!(status_str(res.status), expect["status"].as_str().unwrap(), "{name}: {}", res.output);
    if let Some(s) = expect.get("output_contains").and_then(Value::as_str) {
        assert!(res.output.contains(s), "{name}: output {:?} lacks {s:?}", res.output);
    }
    if let Some(s) = expect.get("output_excludes").and_then(Value::as_str) {
        assert!(!res.output.contains(s), "{name}: output {:?} contains {s:?}", res.output);
    }
    if let Some(s) = expect.get("output_equals").and_then(Value::as_str) {
        assert_eq!(res.output, s, "{name}");
    }
    if let Some(code) = expect.get("exit_code").and_then(Value::as_i64) {
        assert_eq!(res.exit_code, Some(code as i32), "{name}");
    }
    if let Some(file) = expect.get("file") {
        let path = ws.join(file["path"].as_str().unwrap());
        let got = std::fs::read_to_string(&path).unwrap_or_else(|e| panic!("{name}: {}: {e}", path.display()));
        assert_eq!(got, file["content"].as_str().unwrap(), "{name}");
    }
}

#[test]
fn catalog_runner_examples_hold() {
    let mut ran = 0;
    for tool in catalog().iter().filter(|t| t["executor"] == "runner") {
        let tool_name = tool["name"].as_str().unwrap();
        for ex in tool["examples"].as_array().unwrap() {
            let name = format!("{tool_name}/{}", ex["name"].as_str().unwrap());
            let ws = TempDir::new().unwrap();
            if let Some(files) = ex.get("setup_files").and_then(Value::as_object) {
                for (rel, content) in files {
                    let p = ws.path().join(rel);
                    std::fs::create_dir_all(p.parent().unwrap()).unwrap();
                    std::fs::write(p, content.as_str().unwrap()).unwrap();
                }
            }
            let engine = RunnerEngine::new(ws.path()).unwrap();
            if ex.get("read_first").and_then(Value::as_bool) == Some(true) {
                let path = ex["arguments"]["file_path"].clone();
                let r = call(&engine, "fs.read", "pre", json!({ "file_path": path }));
                assert_eq!(r.status, ToolStatus::Ok, "{name}: pre-read failed: {}", r.output);
            }
            let res = call(&engine, tool_name, "exec", ex["arguments"].clone());
            check(&name, ws.path(), &ex["expect"], &res);
            ran += 1;
        }
    }
    assert!(ran > 0);
}

/// Model-facing and protocol 1.0 names stay dispatchable for one minor version, so an
/// older control plane that still sends `Read` or `TaskOutput` keeps working.
#[test]
fn compatibility_aliases_still_dispatch() {
    let ws = TempDir::new().unwrap();
    std::fs::write(ws.path().join("a.txt"), "alias ok\n").unwrap();
    let engine = RunnerEngine::new(ws.path()).unwrap();
    let r = call(&engine, "Read", "a1", json!({"file_path": "a.txt"}));
    assert_eq!(r.status, ToolStatus::Ok);
    assert!(r.output.contains("alias ok"));
    let r = call(&engine, "TaskOutput", "a2", json!({"task_id": "missing"}));
    assert!(r.output.contains("not found"), "{}", r.output);
    let r = call(&engine, "no.such_tool", "a3", json!({}));
    assert!(r.output.contains("unsupported tool"), "{}", r.output);
}
