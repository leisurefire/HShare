// SPDX-License-Identifier: GPL-3.0-only
//! One LAN session per desktop instance. No Go pointer survives an ABI call.
//! The reader drains events through EOF, including during shutdown, before
//! the next session can bind the same discovery port.
use crate::engine;
use serde_json::Value;
use std::sync::{mpsc, Arc, Mutex};
use tokio::sync::mpsc as commands;

struct Inbox {
    rx: mpsc::Receiver<Vec<u8>>,
    pending: Option<Vec<u8>>,
}
struct Session {
    inbox: Arc<Mutex<Inbox>>,
    tx: Option<commands::Sender<Value>>,
    thread: std::thread::JoinHandle<()>,
}
static SESSION: Mutex<Option<Session>> = Mutex::new(None);

fn guard(f: impl FnOnce() -> usize + std::panic::UnwindSafe) -> usize {
    std::panic::catch_unwind(f).unwrap_or(0)
}

// op 1 opens a session, 2 enqueues a command, 3 closes the sending end.
// SAFETY: for ops 1 and 2, input points to len readable bytes until return.
#[no_mangle]
pub unsafe extern "C" fn hs_lan_command(op: usize, input: *const u8, len: usize) -> usize {
    guard(|| {
        let Ok(mut session) = SESSION.lock() else {
            return 0;
        };
        if op == 3 {
            if let Some(s) = session.as_mut() {
                s.tx.take();
            }
            return 1;
        }
        if input.is_null() || len == 0 || len > 32 * 1024 * 1024 {
            return 0;
        }
        let bytes = unsafe { std::slice::from_raw_parts(input, len) };
        let Ok(cmd) = serde_json::from_slice::<Value>(bytes) else {
            return 0;
        };
        if op == 2 {
            return session
                .as_ref()
                .and_then(|s| s.tx.as_ref())
                .is_some_and(|tx| tx.try_send(cmd).is_ok()) as usize;
        }
        if op != 1 || session.is_some() {
            return 0;
        }
        let (tx, commands) = commands::channel(32);
        let (sender, rx) = mpsc::sync_channel(128);
        let Ok(thread) = std::thread::Builder::new()
            .name("HShare LAN".into())
            .spawn(move || {
                if let Ok(runtime) = tokio::runtime::Builder::new_current_thread()
                    .enable_all()
                    .build()
                {
                    let events = Arc::new(engine::Events(sender));
                    let _ = runtime.block_on(engine::run(cmd, commands, events));
                }
            })
        else {
            return 0;
        };
        *session = Some(Session {
            inbox: Arc::new(Mutex::new(Inbox { rx, pending: None })),
            tx: Some(tx),
            thread,
        });
        1
    })
}

// One reader. Zero is EOF. A size greater than capacity requests a larger
// buffer without consuming the pending event.
// SAFETY: out points to capacity writable bytes for the duration of this call.
#[no_mangle]
pub unsafe extern "C" fn hs_lan_read(out: *mut u8, capacity: usize) -> usize {
    guard(|| {
        if out.is_null() {
            return 0;
        }
        let inbox = {
            let Ok(state) = SESSION.lock() else { return 0 };
            let Some(s) = state.as_ref() else { return 0 };
            s.inbox.clone()
        };
        let Ok(mut reader) = inbox.lock() else {
            return 0;
        };
        if let Some(event) = reader.pending.take().or_else(|| reader.rx.recv().ok()) {
            let n = event.len();
            if n > capacity {
                reader.pending = Some(event)
            } else {
                unsafe { std::ptr::copy_nonoverlapping(event.as_ptr(), out, n) };
            }
            return n;
        }
        drop(reader);
        if let Ok(mut state) = SESSION.lock() {
            if let Some(s) = state.take() {
                let _ = s.thread.join();
            }
        }
        0
    })
}
