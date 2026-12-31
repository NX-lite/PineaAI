use crate::transcript::write_output_log;
use std::collections::HashMap;
use std::path::Path;
use std::process::Stdio;
use std::time::Duration;
use tokio::io::AsyncReadExt;
use tokio::process::Command;
use tokio_util_cancel::CancellationToken;

pub const DEFAULT_BASH_TIMEOUT_MS: u64 = 120_000;
pub const MAX_BASH_CAPTURE_BYTES: usize = 64 * 1024;
pub const MAX_BASH_RETURN_CHARS: usize = 24 * 1024;

#[derive(Debug, Clone)]
pub struct BashResult {
    pub exit_code: i32,
    pub output: String,
    pub cancelled: bool,
    pub timed_out: bool,
}

pub fn select_shell() -> &'static str {
    if Path::new("/bin/bash").is_file() {
        "/bin/bash"
    } else {
        "/bin/sh"
    }
}

pub async fn run_bash_command(
    command: &str,
    cwd: &Path,
    session_dir: &Path,
    turn: usize,
    call_idx: usize,
    env_vars: &HashMap<String, String>,
    timeout_ms: Option<u64>,
    cancel: CancellationToken,
) -> Result<BashResult, String> {
    let shell = select_shell();
    let mut cmd = Command::new(shell);
    cmd.arg("-c")
        .arg(command)
        .current_dir(cwd)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);

    for (k, v) in env_vars {
        cmd.env(k, v);
    }

    #[cfg(unix)]
    unsafe {
        cmd.pre_exec(|| {
            libc::setpgid(0, 0);
            Ok(())
        });
    }

    let mut child = cmd
        .spawn()
        .map_err(|e| format!("failed to spawn shell ({shell}): {e}"))?;
    let pid = child.id();

    let mut stdout_pipe = child.stdout.take();
    let mut stderr_pipe = child.stderr.take();

    let stdout_task = tokio::spawn(async move {
        let mut buf = Vec::new();
        if let Some(ref mut pipe) = stdout_pipe {
            let mut chunk = [0u8; 4096];
            while let Ok(n) = pipe.read(&mut chunk).await {
                if n == 0 {
                    break;
                }
                if buf.len() < MAX_BASH_CAPTURE_BYTES {
                    let take = (MAX_BASH_CAPTURE_BYTES - buf.len()).min(n);
                    buf.extend_from_slice(&chunk[..take]);
                }
            }
        }
        buf
    });

    let stderr_task = tokio::spawn(async move {
        let mut buf = Vec::new();
        if let Some(ref mut pipe) = stderr_pipe {
            let mut chunk = [0u8; 4096];
            while let Ok(n) = pipe.read(&mut chunk).await {
                if n == 0 {
                    break;
                }
                if buf.len() < MAX_BASH_CAPTURE_BYTES {
                    let take = (MAX_BASH_CAPTURE_BYTES - buf.len()).min(n);
                    buf.extend_from_slice(&chunk[..take]);
                }
            }
        }
        buf
    });

    let timeout_dur = Duration::from_millis(timeout_ms.unwrap_or(DEFAULT_BASH_TIMEOUT_MS).max(100));
    let mut cancelled = false;
    let mut timed_out = false;
    let mut exit_code = -1;

    tokio::select! {
        res = child.wait() => {
            if let Ok(status) = res {
                exit_code = status.code().unwrap_or(-1);
            }
        }
        _ = cancel.cancelled() => {
            cancelled = true;
            kill_process_group(pid).await;
            let _ = child.wait().await;
        }
        _ = tokio::time::sleep(timeout_dur) => {
            timed_out = true;
            kill_process_group(pid).await;
            let _ = child.wait().await;
        }
    }

    let out_bytes = stdout_task.await.unwrap_or_default();
    let err_bytes = stderr_task.await.unwrap_or_default();
    let stdout_str = String::from_utf8_lossy(&out_bytes).to_string();
    let stderr_str = String::from_utf8_lossy(&err_bytes).to_string();

    let mut combined = String::new();
    if !stdout_str.is_empty() {
        combined.push_str(&stdout_str);
    }
    if !stderr_str.is_empty() {
        if !combined.is_empty() && !combined.ends_with('\n') {
            combined.push('\n');
        }
        combined.push_str(&stderr_str);
    }
    if cancelled {
        if !combined.is_empty() && !combined.ends_with('\n') {
            combined.push('\n');
        }
        combined.push_str("[cancelled]");
    } else if timed_out {
        if !combined.is_empty() && !combined.ends_with('\n') {
            combined.push('\n');
        }
        combined.push_str(&format!("[timed out after {}ms]", timeout_dur.as_millis()));
    }

    let _ = write_output_log(session_dir, turn, call_idx, command, &combined);

    let truncated = if combined.chars().count() > MAX_BASH_RETURN_CHARS {
        let head: String = combined.chars().take(MAX_BASH_RETURN_CHARS).collect();
        format!("{head}\n...[output truncated]")
    } else {
        combined
    };

    Ok(BashResult {
        exit_code,
        output: truncated,
        cancelled,
        timed_out,
    })
}

async fn kill_process_group(pid: Option<u32>) {
    #[cfg(unix)]
    if let Some(p) = pid {
        let pgid = p as libc::pid_t;
        unsafe {
            libc::killpg(pgid, libc::SIGTERM);
        }
        tokio::time::sleep(Duration::from_millis(150)).await;
        unsafe {
            libc::killpg(pgid, libc::SIGKILL);
        }
    }
    #[cfg(not(unix))]
    let _ = pid;
}

// Lightweight local cancellation token module so we don't need an extra tokio-util crate dep.
pub mod tokio_util_cancel {
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::Arc;
    use tokio::sync::Notify;

    #[derive(Clone, Debug)]
    pub struct CancellationToken {
        inner: Arc<Inner>,
    }

    #[derive(Debug)]
    struct Inner {
        cancelled: AtomicBool,
        notify: Notify,
    }

    impl Default for CancellationToken {
        fn default() -> Self {
            Self::new()
        }
    }

    impl CancellationToken {
        pub fn new() -> Self {
            Self {
                inner: Arc::new(Inner {
                    cancelled: AtomicBool::new(false),
                    notify: Notify::new(),
                }),
            }
        }

        pub fn cancel(&self) {
            self.inner.cancelled.store(true, Ordering::SeqCst);
            self.inner.notify.notify_waiters();
        }

        pub fn is_cancelled(&self) -> bool {
            self.inner.cancelled.load(Ordering::SeqCst)
        }

        pub async fn cancelled(&self) {
            loop {
                if self.is_cancelled() {
                    return;
                }
                let notified = self.inner.notify.notified();
                if self.is_cancelled() {
                    return;
                }
                notified.await;
            }
        }
    }
}
