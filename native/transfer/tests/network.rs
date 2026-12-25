use hshare_common::{File, Host};
use hshare_transfer::{
    listen, read_preview, receive_legacy, receive_p2p, send_lan, send_legacy, send_p2p,
};
use serde_json::{json, Value};
use std::{
    fs,
    io::{BufRead, BufReader, Write},
    net::{Ipv4Addr, TcpListener, TcpStream, UdpSocket},
    path::Path,
    sync::{
        mpsc::{self, Receiver},
        Arc,
    },
    thread,
    time::Duration,
};

const LOCAL: Ipv4Addr = Ipv4Addr::LOCALHOST;

fn pair() -> (TcpStream, TcpStream) {
    let listener = TcpListener::bind((LOCAL, 0)).unwrap();
    let client = TcpStream::connect(listener.local_addr().unwrap()).unwrap();
    let (server, _) = listener.accept().unwrap();
    (client, server)
}

fn host(folder: &Path, port: u16, accept: bool) -> (Host, Receiver<(String, Value)>) {
    let (tx, rx) = mpsc::channel();
    let folder = folder.to_owned();
    (
        Host {
            config: Arc::new(
                move || json!({"folder":folder,"nickname":"Test","device":"Test PC","summary":"test","dfile_port":port}),
            ),
            decide: Arc::new(move |_| accept),
            event: Arc::new(move |kind, detail| {
                let _ = tx.send((kind.to_owned(), detail));
            }),
            peers: Arc::new(Vec::new),
        },
        rx,
    )
}

fn examples(dir: &Path) -> Vec<File> {
    [
        ("分享.bin", 900_001),
        ("empty.txt", 0),
        ("第三份.zip", 3355),
    ]
    .into_iter()
    .map(|(name, size)| {
        let path = dir.join(name);
        fs::write(
            &path,
            (0..size).map(|i| (i % 251) as u8).collect::<Vec<_>>(),
        )
        .unwrap();
        File {
            inline: None,
            name: name.into(),
            size,
            path,
        }
    })
    .collect()
}

fn verify(dir: &Path, files: &[File]) {
    for f in files {
        assert_eq!(
            fs::read(dir.join(&f.name)).unwrap(),
            fs::read(&f.path).unwrap()
        )
    }
    assert_eq!(fs::read_dir(dir).unwrap().count(), files.len());
}

#[test]
fn legacy_file_and_text() {
    let src = tempfile::tempdir().unwrap();
    let dst = tempfile::tempdir().unwrap();
    let files = examples(src.path());
    let (sender, _) = host(src.path(), 0, true);
    let (receiver, events) = host(dst.path(), 0, true);
    for msg in [None, Some("HShare 跨语言分享")] {
        let (tx, rx) = pair();
        let host = receiver.clone();
        let peer = thread::spawn(move || receive_legacy(rx, &host));
        send_legacy(tx, &sender, "tx", "test", &files, msg).unwrap();
        peer.join().unwrap().unwrap();
    }
    verify(dst.path(), &files);
    assert!(events
        .try_iter()
        .any(|(k, v)| k == "text" && v == "HShare 跨语言分享"));
}

#[test]
fn legacy_reject_and_wrong_target_do_not_write() {
    let dst = tempfile::tempdir().unwrap();
    for target in ["test", "other"] {
        let (tx, rx) = pair();
        let (sender, _) = host(dst.path(), 0, true);
        let (receiver, _) = host(dst.path(), 0, false);
        let peer = thread::spawn(move || receive_legacy(rx, &receiver));
        let err = send_legacy(tx, &sender, "tx", target, &[], Some("denied")).unwrap_err();
        assert!(err.contains("rejected"), "{err}");
        assert_eq!(peer.join().unwrap().is_ok(), target == "test");
    }
    assert_eq!(fs::read_dir(dst.path()).unwrap().count(), 0);
}

#[test]
fn dtcp_and_dfile_direct() {
    let src = tempfile::tempdir().unwrap();
    let dst = tempfile::tempdir().unwrap();
    let files = examples(src.path());
    let (receiver, _) = host(dst.path(), 0, true);
    let server = listen(receiver, 0, 0).unwrap();
    let cmd = TcpStream::connect((LOCAL, server.dtcp_port())).unwrap();
    let mut progress = vec![];
    send_lan(cmd, server.dfile_port(), &files, |done, total| {
        progress.push((done, total))
    })
    .unwrap();
    assert_eq!(progress.last(), Some(&(903356, 903356)));
    assert!(progress.windows(2).all(|p| p[0].0 <= p[1].0));
    verify(dst.path(), &files);
}

#[test]
fn inline_text_over_dfile_needs_no_source_file() {
    let dst = tempfile::tempdir().unwrap();
    let (receiver, _) = host(dst.path(), 0, true);
    let server = listen(receiver, 0, 0).unwrap();
    let cmd = TcpStream::connect((LOCAL, server.dtcp_port())).unwrap();
    let bytes = "中文 text".repeat(1024).into_bytes();
    let file = File {
        name: "1.txt".into(),
        path: Default::default(),
        size: bytes.len() as u64,
        inline: Some(bytes.clone().into()),
    };
    send_lan(cmd, server.dfile_port(), &[file], |_, _| {}).unwrap();
    assert_eq!(fs::read(dst.path().join("1.txt")).unwrap(), bytes);
}

#[test]
fn reject_before_preview_is_distinct() {
    let (cmd, mut peer) = pair();
    peer.write_all(b"Huawei.DTCP.Version:700\n-12345\nreject\n")
        .unwrap();
    let err = send_lan(cmd, 1234, &[], |_, _| {}).unwrap_err();
    assert!(err.contains("previewOK=false"), "{err}");
}

#[test]
fn dtcp_preview_confirm_or_reject() {
    let src = tempfile::tempdir().unwrap();
    let files = examples(src.path());
    let (sender, _) = host(src.path(), 0, true);
    for accept in [false, true] {
        let dst = tempfile::tempdir().unwrap();
        let (server_host, _) = host(dst.path(), 0, false);
        let udp = listen(server_host, 0, 0).unwrap();
        let (receiver, events) = host(dst.path(), udp.dfile_port(), accept);
        let (cmd, rx) = pair();
        let (data, mut data_rx) = pair();
        let (preview_tx, preview_rx) = mpsc::channel();
        let reader = thread::spawn(move || {
            let preview = read_preview(&mut data_rx).unwrap();
            assert_eq!(preview.files[0], ("分享.bin".into(), 900001));
            preview_tx.send(preview).unwrap();
            data_rx
        });
        let peer = thread::spawn(move || receive_p2p(rx, preview_rx, &receiver, "test"));
        let result = send_p2p(cmd, || Ok(data), udp.dfile_port(), &sender, "tx", &files);
        let inbound = peer.join().unwrap();
        let _data = reader.join().unwrap();
        if accept {
            result.unwrap();
            inbound.unwrap();
            verify(dst.path(), &files);
        } else {
            assert!(result.unwrap_err().contains("previewOK=true"));
            assert!(inbound.unwrap_err().contains("rejected"));
            assert_eq!(fs::read_dir(dst.path()).unwrap().count(), 0);
        }
        let last = events
            .try_iter()
            .filter(|(k, _)| k == "task")
            .last()
            .unwrap()
            .1;
        assert_eq!(last["state"], if accept { "done" } else { "rejected" });
    }
}

#[test]
fn dtcp_keepalive_cancel_during_decision() {
    let dir = tempfile::tempdir().unwrap();
    let (mut host, _) = host(dir.path(), 0, false);
    let (release, blocked) = mpsc::channel::<bool>();
    let blocked = std::sync::Mutex::new(blocked);
    host.decide = Arc::new(move |_| {
        blocked
            .lock()
            .unwrap()
            .recv_timeout(Duration::from_secs(5))
            .unwrap_or(false)
    });
    let server = listen(host, 0, 0).unwrap();
    let mut s = TcpStream::connect((LOCAL, server.dtcp_port())).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    let mut lines = BufReader::new(s.try_clone().unwrap()).lines();
    writeln!(s, "Huawei.DTCP.Version:900").unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "Huawei.DTCP.Version:700");
    assert!(lines.next().unwrap().unwrap().starts_with('-'));
    assert_eq!(lines.next().unwrap().unwrap(), "previewOK");
    s.write_all(b"Negotiate#17\nSendPreviewRest\nKeepAlive\ncancel\n")
        .unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "KeepAliveACK");
    assert_eq!(lines.next().unwrap().unwrap(), "cancelACK");
    drop(release);
}

#[test]
fn native_dftp_declined_with_explicit_response() {
    let dir = tempfile::tempdir().unwrap();
    let (host, _) = host(dir.path(), 0, true);
    let server = listen(host, 0, 0).unwrap();
    let mut s = TcpStream::connect((LOCAL, server.dtcp_port())).unwrap();
    s.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
    let mut lines = BufReader::new(s.try_clone().unwrap()).lines();
    writeln!(s, "Huawei.DTCP.Version:900").unwrap();
    for _ in 0..3 {
        lines.next().unwrap().unwrap();
    }
    assert_eq!(lines.next().unwrap().unwrap(), "confirm");
    for request in [
        "dftpCreateNativeSocketRequest",
        "dftpCreateNativeClientSocket",
        "dftpCreateNativeServerSocket",
    ] {
        writeln!(s, "{request}").unwrap();
        assert_eq!(
            lines.next().unwrap().unwrap(),
            "dftpCreateNativeSocketResponseNone"
        );
    }
    s.write_all(b"dfileCreateSocketServerPortReq\n").unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "DfileStartServerOk");
    s.write_all(b"DfileBatchFinishOk\n").unwrap();
}

#[test]
fn no_anonymous_udp_without_auto_accept() {
    let dir = tempfile::tempdir().unwrap();
    let (host, _) = host(dir.path(), 0, false);
    let server = listen(host, 0, 0).unwrap();
    let udp = UdpSocket::bind((LOCAL, 0)).unwrap();
    udp.connect((LOCAL, server.dfile_port())).unwrap();
    udp.set_read_timeout(Some(Duration::from_millis(200)))
        .unwrap();
    let header = [
        1, 0, 0, 0, 0, 1, 0, 15, 0, 1, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 1, b'a',
    ];
    udp.send(&header).unwrap();
    udp.send(&[4, 3, 0, 0, 0, 1, 0, 7, 0, 1, 0, 0, 0, 0, 1])
        .unwrap();
    assert!(udp.recv(&mut [0; 128]).is_err());
    assert_eq!(fs::read_dir(dir.path()).unwrap().count(), 0);
}

#[test]
fn lost_middle_and_tail_blocks_recovered() {
    let src = tempfile::tempdir().unwrap();
    let dst = tempfile::tempdir().unwrap();
    let files = examples(src.path());
    let (receiver, _) = host(dst.path(), 0, true);
    let server = listen(receiver, 0, 0).unwrap();
    let endpoint = std::net::SocketAddr::from((LOCAL, server.dfile_port()));
    let proxy = UdpSocket::bind((LOCAL, 0)).unwrap();
    proxy
        .set_read_timeout(Some(Duration::from_secs(4)))
        .unwrap();
    let port = proxy.local_addr().unwrap().port();
    let relay = thread::spawn(move || {
        let mut sender = None;
        let mut buf = [0u8; 2048];
        let mut dropped = [false; 2];
        let mut retry = false;
        loop {
            let (n, from) = proxy.recv_from(&mut buf).unwrap();
            if from == endpoint {
                if buf[0] == 5 && n > 14 {
                    retry = true;
                }
                proxy.send_to(&buf[..n], sender.unwrap()).unwrap();
            } else {
                sender = Some(from);
                if buf[0] == 4 && n >= 14 {
                    let id = u16::from_be_bytes([buf[8], buf[9]]);
                    let seq = u32::from_be_bytes(buf[10..14].try_into().unwrap());
                    if id == 1 && seq == 23 && !dropped[0] {
                        dropped[0] = true;
                        continue;
                    }
                    if id == 3 && buf[1] == 3 && !dropped[1] {
                        dropped[1] = true;
                        continue;
                    }
                }
                proxy.send_to(&buf[..n], endpoint).unwrap();
                if buf[0] == 7 {
                    break;
                }
            }
        }
        (dropped, retry)
    });
    let cmd = TcpStream::connect((LOCAL, server.dtcp_port())).unwrap();
    send_lan(cmd, port, &files, |_, _| {}).unwrap();
    assert_eq!(relay.join().unwrap(), ([true, true], true));
    verify(dst.path(), &files);
}
