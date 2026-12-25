//! HShare file transport. DTCP/DFile is used by phones over Wi-Fi Direct
//! and compatible LAN peers. The original honshare protocol uses a separate
//! control connection plus a reverse data connection.
mod control;
mod dfile;
mod dtcp;
mod legacy;
mod preview;
mod storage;

pub use dfile::{listen, Server};
pub use dtcp::{receive_p2p, receive_p2p_negotiated, send_lan, send_p2p};
pub use legacy::{receive_legacy, send_legacy};
pub use preview::{read_preview, read_preview_for_version, Preview};

use std::sync::atomic::{AtomicU64, Ordering};

fn next_id() -> String {
    static NEXT: AtomicU64 = AtomicU64::new(1);
    format!("rx{}", NEXT.fetch_add(1, Ordering::Relaxed))
}
