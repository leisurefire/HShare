use hshare_common::{File, Host};
use hshare_transfer::{
    listen, read_preview, receive_legacy, receive_p2p, send_lan, send_legacy, send_p2p, Preview,
};
use serde_json::{json, Value};
use std::{
    fs,
    io::{BufRead, BufReader, Read, Write},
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
    let mut lines = BufReader::new(peer).lines();
    assert_eq!(lines.next().unwrap().unwrap(), "Huawei.DTCP.Version:700");
    assert_eq!(lines.next().unwrap().unwrap(), "rejectOK");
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
        let result = send_p2p(cmd, || Ok(data), 0, &sender, "tx", &files);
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
fn many_files_share_one_preview_and_one_decision() {
    use std::sync::atomic::{AtomicUsize, Ordering};
    let dst = tempfile::tempdir().unwrap();
    let (sender, _) = host(dst.path(), 0, false);
    let udp = listen(sender.clone(), 0, 0).unwrap();
    let (mut receiver, events) = host(dst.path(), udp.dfile_port(), false);
    let asks = Arc::new(AtomicUsize::new(0));
    receiver.decide = {
        let asks = asks.clone();
        Arc::new(move |_| asks.fetch_add(1, Ordering::Relaxed) == 0)
    };
    let files: Vec<_> = (0..81u8)
        .map(|i| File {
            name: format!("transfer-{i:03}-multi-batch-preview-test.bin"),
            size: 1500,
            inline: Some(vec![i; 1500].into()),
            path: Default::default(),
        })
        .collect();
    let (cmd, rx) = pair();
    let (data, mut stream) = pair();
    let (tx, previews) = mpsc::channel();
    let reader = thread::spawn(move || {
        let preview = read_preview(&mut stream).unwrap();
        assert_eq!(preview.files.len(), 81);
        tx.send(preview).unwrap();
        stream
    });
    let peer = thread::spawn(move || receive_p2p(rx, previews, &receiver, "test"));
    send_p2p(cmd, || Ok(data), 0, &sender, "tx", &files).unwrap();
    peer.join().unwrap().unwrap();
    reader.join().unwrap();
    assert_eq!(asks.load(Ordering::Relaxed), 1);
    for (i, file) in files.iter().enumerate() {
        assert_eq!(
            fs::read(dst.path().join(&file.name)).unwrap(),
            vec![i as u8; 1500]
        );
    }
    let progress: Vec<_> = events
        .try_iter()
        .filter_map(|(_, v)| v["done"].as_u64())
        .collect();
    assert_eq!(progress.last(), Some(&(81 * 1500)));
    assert!(progress.windows(2).all(|w| w[0] <= w[1]));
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
    assert_eq!(lines.next().unwrap().unwrap(), "cancelOK");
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
    s.write_all(b"DfileBatchFinishOk\nKeepAlive\n").unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "KeepAliveACK");
    s.write_all(b"DfileFinishOk\n").unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "finish");
    writeln!(s, "finishOK").unwrap();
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

// A scripted peer, independent of HShare's packet encoder and DTCP parser.
#[test]
fn negotiated_port_mtu_retransmit_and_finish_handshake() {
    let (cmd, mut peer) = pair();
    let udp = UdpSocket::bind((LOCAL, 0)).unwrap();
    let port = udp.local_addr().unwrap().port();
    let script = thread::spawn(move || {
        let wait = Some(Duration::from_secs(3));
        peer.set_read_timeout(wait).unwrap();
        udp.set_read_timeout(wait).unwrap();
        let mut lines = BufReader::new(peer.try_clone().unwrap()).lines();
        assert_eq!(lines.next().unwrap().unwrap(), "Huawei.DTCP.Version:700");
        writeln!(
            peer,
            "Huawei.DTCP.Version:800:1:0:usbAbilityName:0\nKeepAlive\n55\npreviewOK\ncommonCmd#dfilePort:{port}\nconfirm"
        )
        .unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "KeepAliveACK");
        assert_eq!(lines.next().unwrap().unwrap(), "dfileCreateSocketServerReq");
        writeln!(peer, "DfileStartServerOk").unwrap();
        let mut buf = [0; 2048];
        let (n, addr) = udp.recv_from(&mut buf).unwrap();
        assert_eq!(
            &buf[..n],
            &[8, 0, 0, 0, 0, 0, 0, 8, 5, 192, 0, 1, 0, 0, 0, 1]
        );
        udp.connect(addr).unwrap();
        udp.send(&[8, 0, 0, 0, 0, 0, 0, 8, 4, 0, 0, 1, 0, 0, 0, 1])
            .unwrap();
        let n = udp.recv(&mut buf).unwrap();
        assert_eq!(
            &buf[..n],
            &[1, 0, 0, 0, 0, 1, 0, 15, 0, 1, 0, 1, 0, 0, 0, 0, 0, 0, 7, 229, 0, 1, b'x']
        );
        udp.send(&[2, 0, 0, 0, 0, 1, 0, 2, 0, 1]).unwrap();
        for (seq, flags, len) in [(0, 0, 1024), (1, 1, 1024), (2, 3, 15)] {
            assert_eq!(udp.recv(&mut buf).unwrap(), len);
            assert_eq!(&buf[..6], &[4, flags, 0, 0, 0, 1]);
            assert_eq!(&buf[8..14], &[0, 1, 0, 0, 0, seq]);
        }
        writeln!(peer, "KeepAlive").unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "KeepAliveACK");
        udp.send(&[
            5, 0, 0, 0, 0, 1, 0, 12, 0, 200, 0, 0, 0, 1, 0, 1, 0, 0, 0, 1,
        ])
        .unwrap();
        assert_eq!(udp.recv(&mut buf).unwrap(), 1024);
        assert_eq!(&buf[..14], &[4, 5, 0, 0, 0, 1, 3, 248, 0, 1, 0, 0, 0, 1]);
        assert_eq!(&buf[14..1024], &[42; 1010]);
        udp.send(&[6, 0, 0, 0, 0, 1, 0, 2, 0, 1]).unwrap();
        for _ in 0..3 {
            let n = udp.recv(&mut buf).unwrap();
            assert_eq!(&buf[..n], &[7, 0, 0, 0, 0, 1, 0, 0]);
        }
        assert_eq!(lines.next().unwrap().unwrap(), "DfileFinishOk");
        writeln!(peer, "DfilePercent#100\nfinish").unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "finishOK");
    });
    let file = File {
        name: "x".into(),
        path: Default::default(),
        size: 2021,
        inline: Some(vec![42; 2021].into()),
    };
    let result = send_lan(cmd, 0, &[file], |_, _| {});
    script.join().unwrap();
    result.unwrap();
}

#[test]
fn negotiated_mtu_splits_utf8_names_and_scopes_retries_to_each_batch() {
    let (cmd, mut peer) = pair();
    let udp = UdpSocket::bind((LOCAL, 0)).unwrap();
    let port = udp.local_addr().unwrap().port();
    let script = thread::spawn(move || {
        let wait = Some(Duration::from_secs(4));
        peer.set_read_timeout(wait).unwrap();
        udp.set_read_timeout(wait).unwrap();
        let mut lines = BufReader::new(peer.try_clone().unwrap()).lines();
        assert_eq!(lines.next().unwrap().unwrap(), "Huawei.DTCP.Version:700");
        writeln!(peer, "Huawei.DTCP.Version:700\n55\npreviewOK\nconfirm").unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "dfileCreateSocketServerReq");
        writeln!(peer, "DfileStartServerOk").unwrap();
        let mut buf = [0; 2048];
        let (_, addr) = udp.recv_from(&mut buf).unwrap();
        udp.connect(addr).unwrap();
        udp.send(&[8, 0, 0, 0, 0, 0, 0, 8, 2, 0, 0, 1, 0, 0, 0, 1])
            .unwrap();
        for id in 1..=3 {
            assert_eq!(udp.recv(&mut buf).unwrap(), 293);
            assert_eq!(&buf[..12], &[1, 0, 0, 0, 0, id, 1, 29, 0, 1, 0, 1]);
            udp.send(&[2, 0, 0, 0, 0, id, 0, 2, 0, 1]).unwrap();
            assert_eq!(udp.recv(&mut buf).unwrap(), 15);
            assert_eq!((buf[0], buf[5], buf[14]), (4, id, id));
            if id > 1 {
                udp.send(&[6, 0, 0, 0, 0, id - 1, 0, 2, 0, 1]).unwrap();
                udp.send(&[
                    5, 0, 0, 0, 0, id, 0, 12, 0, 200, 0, 0, 0, 1, 0, 1, 0, 0, 0, 0,
                ])
                .unwrap();
                assert_eq!(udp.recv(&mut buf).unwrap(), 15);
                assert_eq!((buf[0], buf[1], buf[5], buf[14]), (4, 7, id, id));
            }
            udp.send(&[6, 0, 0, 0, 0, id, 0, 2, 0, 1]).unwrap();
            for _ in 0..3 {
                assert_eq!(udp.recv(&mut buf).unwrap(), 8);
                assert_eq!(&buf[..8], &[7, 0, 0, 0, 0, id, 0, 0]);
            }
            let line = lines.next().unwrap().unwrap();
            assert_eq!(
                line,
                if id < 3 {
                    "DfileBatchFinishOk"
                } else {
                    "DfileFinishOk"
                }
            );
        }
        writeln!(peer, "finish").unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "finishOK");
    });
    let src = tempfile::tempdir().unwrap();
    let files = (1..=3u8)
        .map(|id| {
            let path = src.path().join(id.to_string());
            fs::write(&path, [id]).unwrap();
            File {
                name: format!("{}{id}", "\u{5206}".repeat(90)),
                path,
                size: 1,
                inline: None,
            }
        })
        .collect::<Vec<_>>();
    let mut progress = Vec::new();
    let result = send_lan(cmd, port, &files, |done, total| {
        progress.push((done, total))
    });
    script.join().unwrap();
    result.unwrap();
    assert_eq!(progress.last(), Some(&(3, 3)));
    assert!(progress.iter().all(|p| p.1 == 3));
    assert!(progress.windows(2).all(|w| w[0].0 < w[1].0));
}

#[test]
fn cancel_while_waiting_for_udp_setting() {
    let (cmd, mut peer) = pair();
    let udp = UdpSocket::bind((LOCAL, 0)).unwrap();
    let port = udp.local_addr().unwrap().port();
    let script = thread::spawn(move || {
        let wait = Some(Duration::from_secs(3));
        peer.set_read_timeout(wait).unwrap();
        udp.set_read_timeout(wait).unwrap();
        let mut lines = BufReader::new(peer.try_clone().unwrap()).lines();
        writeln!(
            peer,
            "Huawei.DTCP.Version:600\n-7\nconfirm\nDfileStartServerOk"
        )
        .unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "Huawei.DTCP.Version:700");
        assert_eq!(lines.next().unwrap().unwrap(), "dfileCreateSocketServerReq");
        udp.recv_from(&mut [0; 128]).unwrap();
        writeln!(peer, "KeepAlive\ncancel").unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "KeepAliveACK");
        assert_eq!(lines.next().unwrap().unwrap(), "cancelOK");
        assert!(lines.next().is_none());
    });
    let file = File {
        name: "x".into(),
        path: Default::default(),
        size: 1,
        inline: Some(vec![42].into()),
    };
    let err = send_lan(cmd, port, &[file], |_, _| {}).unwrap_err();
    script.join().unwrap();
    assert!(err.contains("canceled by peer"), "{err}");
}

#[test]
fn local_abort_completes_cancel_exchange() {
    let (cmd, mut peer) = pair();
    let script = thread::spawn(move || {
        peer.set_read_timeout(Some(Duration::from_secs(3))).unwrap();
        let mut lines = BufReader::new(peer.try_clone().unwrap()).lines();
        writeln!(
            peer,
            "Huawei.DTCP.Version:900\n-1\nconfirm\nDfileStartServerOk"
        )
        .unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "Huawei.DTCP.Version:700");
        assert_eq!(lines.next().unwrap().unwrap(), "dfileCreateSocketServerReq");
        assert_eq!(lines.next().unwrap().unwrap(), "cancel");
        writeln!(peer, "cancelOK").unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "cancelACK");
    });
    let err = send_lan(cmd, 0, &[], |_, _| {}).unwrap_err();
    script.join().unwrap();
    assert!(err.contains("invalid DFile count"));
}

#[test]
fn receive_two_batches_on_announced_port() {
    let dst = tempfile::tempdir().unwrap();
    // The configured UDP port is busy. No listener may replace its owner.
    let occupied = UdpSocket::bind((Ipv4Addr::UNSPECIFIED, 0)).unwrap();
    let busy = occupied.local_addr().unwrap().port();
    let (receiver, events) = host(dst.path(), busy, true);
    let (mut peer, cmd) = pair();
    let (tx, rx) = mpsc::channel();
    let worker = thread::spawn(move || receive_p2p(cmd, rx, &receiver, "phone"));
    let wait = Some(Duration::from_secs(3));
    peer.set_read_timeout(wait).unwrap();
    let mut lines = BufReader::new(peer.try_clone().unwrap()).lines();
    writeln!(peer, "Huawei.DTCP.Version:900:1:0").unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "Huawei.DTCP.Version:700");
    let session = lines.next().unwrap().unwrap();
    writeln!(peer, "KeepAlive").unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "KeepAliveACK");
    tx.send(Preview {
        media: Default::default(),
        session,
        text: None,
        sender: "Phone".into(),
        total: 2,
        files: vec![("a".into(), 1), ("b".into(), 1)],
    })
    .unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "previewOK");
    let announcement = lines.next().unwrap().unwrap();
    let port = announcement
        .strip_prefix("commonCmd#dfilePort:")
        .unwrap()
        .parse::<u16>()
        .unwrap();
    assert_ne!(busy, port);
    assert_eq!(lines.next().unwrap().unwrap(), "confirm");
    writeln!(peer, "dfileCreateSocketServerReq").unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "DfileStartServerOk");
    let udp = UdpSocket::bind((LOCAL, 0)).unwrap();
    udp.connect((LOCAL, port)).unwrap();
    udp.set_read_timeout(wait).unwrap();
    let mut buf = [0; 128];
    for (batch, name) in [(1, b'a'), (2, b'b')] {
        udp.send(&[
            1, 0, 0, 0, 0, batch, 0, 15, 0, 1, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 1, name,
        ])
        .unwrap();
        let n = udp.recv(&mut buf).unwrap();
        assert_eq!(&buf[..n], &[2, 0, 0, 0, 0, batch, 0, 2, 0, 1]);
        udp.send(&[4, 3, 0, 0, 0, batch, 0, 7, 0, 1, 0, 0, 0, 0, name])
            .unwrap();
        for kind in [5, 6] {
            udp.recv(&mut buf).unwrap();
            assert_eq!(buf[0], kind);
        }
        udp.send(&[7, 0, 0, 0, 0, batch, 0, 0]).unwrap();
        if batch == 1 {
            writeln!(peer, "DfileBatchFinishOk\nKeepAlive").unwrap();
            assert_eq!(lines.next().unwrap().unwrap(), "KeepAliveACK");
        }
    }
    writeln!(peer, "DfileFinishOk").unwrap();
    assert_eq!(lines.next().unwrap().unwrap(), "finish");
    writeln!(peer, "finishOK").unwrap();
    worker.join().unwrap().unwrap();
    for name in ["a", "b"] {
        assert_eq!(fs::read(dst.path().join(name)).unwrap(), name.as_bytes());
    }
    let progress: Vec<_> = events
        .try_iter()
        .filter_map(|(_, v)| v["done"].as_u64())
        .collect();
    assert_eq!(progress, [0, 1, 2]);
}

#[test]
fn native_text_preview_requires_consent_and_never_opens_dfile() {
    use hshare_transfer::{read_preview_for_version, receive_p2p_negotiated};
    for accepted in [false, true] {
        let dst = tempfile::tempdir().unwrap();
        let (mut receiver, events) = host(dst.path(), 0, accepted);
        let text = "测试\nhello 🌎";
        receiver.decide = Arc::new(move |offer| {
            assert_eq!(offer["kind"], "text");
            assert_eq!(offer["peer"], "Phone");
            assert_eq!(offer["files"], json!([]));
            assert!(!offer.to_string().contains("hello"));
            accepted
        });
        let (mut peer, cmd) = pair();
        let (mut sender, mut data) = pair();
        let (tx, rx) = mpsc::channel();
        let (version_tx, version_rx) = mpsc::channel();
        let command =
            thread::spawn(move || receive_p2p_negotiated(cmd, rx, &receiver, "id", version_tx));
        let wait = Duration::from_secs(3);
        peer.set_read_timeout(Some(wait)).unwrap();
        sender.set_read_timeout(Some(wait)).unwrap();
        let mut lines = BufReader::new(peer.try_clone().unwrap()).lines();
        writeln!(peer, "Huawei.DTCP.Version:900:1").unwrap();
        assert_eq!(lines.next().unwrap().unwrap(), "Huawei.DTCP.Version:700");
        let session = lines.next().unwrap().unwrap();
        let version = version_rx.recv_timeout(wait).unwrap();
        assert_eq!(version, 900);
        let mut bytes = Vec::new();
        let put = |out: &mut Vec<u8>, s: &str| {
            out.extend((s.len() as u16).to_be_bytes());
            out.extend(s.as_bytes());
        };
        put(&mut bytes, &session);
        bytes.extend(0u64.to_be_bytes());
        bytes.extend(5u32.to_be_bytes());
        bytes.extend(3u32.to_be_bytes());
        for s in ["Phone", "TextInfo", "summary", "source", text] {
            put(&mut bytes, s);
        }
        sender.write_all(&bytes).unwrap();
        tx.send(read_preview_for_version(&mut data, version))
            .unwrap();
        let mut avatar = [1; 4];
        sender.read_exact(&mut avatar).unwrap();
        assert_eq!(avatar, [0; 4]);
        assert_eq!(lines.next().unwrap().unwrap(), "previewOK");
        if accepted {
            assert_eq!(lines.next().unwrap().unwrap(), "confirm");
            assert_eq!(lines.next().unwrap().unwrap(), "finish");
            writeln!(peer, "finishOK").unwrap();
        } else {
            assert_eq!(lines.next().unwrap().unwrap(), "reject");
            writeln!(peer, "rejectOK").unwrap();
        }
        assert_eq!(command.join().unwrap().is_ok(), accepted);
        let mut messages = vec![];
        for (kind, payload) in events.try_iter() {
            if kind == "text" {
                messages.push(payload)
            } else {
                assert!(!payload.to_string().contains("hello"))
            }
        }
        assert_eq!(messages, if accepted { vec![json!(text)] } else { vec![] });
        assert_eq!(fs::read_dir(dst.path()).unwrap().count(), 0);
    }
}
