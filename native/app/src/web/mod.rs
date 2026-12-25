// SPDX-License-Identifier: GPL-3.0-only
//! Local HTTP API. Each request owns its socket, including long-lived SSE.
mod upload;
use super::{s, CliResult, Core};
use hshare::{discovery, files};
use serde_json::{json, Value};
use std::{
    io::{self, BufRead, BufReader, Read, Write},
    net::{TcpListener, TcpStream},
    sync::{
        atomic::{AtomicUsize, Ordering},
        mpsc, Arc,
    },
    thread,
    time::Duration,
};

pub fn run(listener: TcpListener, core: Arc<Core>) -> CliResult<()> {
    let clients = Arc::new(AtomicUsize::new(0));
    for conn in listener.incoming() {
        let mut socket = conn.map_err(|e| e.to_string())?;
        if clients.load(Ordering::Acquire) >= 64 {
            let _ = response(&mut socket, 503, "text/plain", "busy");
            continue;
        }
        let shared = core.clone();
        let clients = clients.clone();
        clients.fetch_add(1, Ordering::AcqRel);
        thread::Builder::new()
            .name("honshare-web".into())
            .spawn(move || {
                let _ = handle(socket, &shared);
                clients.fetch_sub(1, Ordering::AcqRel);
            })
            .map_err(|e| e.to_string())?;
    }
    Ok(())
}

fn response(socket: &mut TcpStream, status: u16, ty: &str, body: &str) -> io::Result<()> {
    let reason = match status {
        200 => "OK",
        400 => "Bad Request",
        403 => "Forbidden",
        405 => "Method Not Allowed",
        413 => "Content Too Large",
        503 => "Service Unavailable",
        _ => "Internal Server Error",
    };
    write!(socket,"HTTP/1.1 {status} {reason}\r\nContent-Type: {ty}; charset=utf-8\r\nCache-Control: no-store\r\nX-Content-Type-Options: nosniff\r\nX-Frame-Options: DENY\r\nConnection: close\r\nContent-Length: {}\r\n\r\n{body}",body.len())
}

fn error(socket: &mut TcpStream, status: u16, why: &str) -> io::Result<()> {
    response(socket, status, "text/plain", why)
}

fn incoming(request: &Value) -> Value {
    let files = request["files"]
        .as_array()
        .into_iter()
        .flatten()
        .enumerate()
        .map(|(i, name)| {
            let size = request["sizes"][i]
                .as_u64()
                .or_else(|| {
                    if i == 0 && request["files"].as_array()?.len() == 1 {
                        request["size"].as_u64()
                    } else {
                        None
                    }
                })
                .unwrap_or_default();
            json!({"task_fileName":name,"task_fileSize":size})
        })
        .collect::<Vec<_>>();
    json!({"id":request["id"],"peer":{"nickname":request["peer"]},
        "meta":{"kind":request["kind"],"summary":hshare::summary(request,false),"thumbnail":request["thumbnail"],"files":files,"totalSize":request["size"],"text":{"text":s(request,"text")}}})
}

fn events(socket: &mut TcpStream, core: &Core) -> io::Result<()> {
    let events = core.subscribe();
    write!(socket,"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\nConnection: close\r\n\r\nevent: hello\ndata: {{}}\n\n")?;
    loop {
        match events.recv_timeout(Duration::from_secs(15)) {
            Ok(mut event) => {
                if event["kind"] == "incoming" {
                    event["data"] = incoming(&event["data"]);
                }
                if event["kind"] == "error" && s(&event, "message").is_empty() {
                    event["message"] = event["data"]["error"].clone();
                }
                let kind = s(&event, "kind");
                if kind == "peer" {
                    continue;
                }
                write!(socket, "event: {kind}\ndata: {event}\n\n")?;
            }
            Err(mpsc::RecvTimeoutError::Timeout) => socket.write_all(b": keepalive\n\n")?,
            Err(mpsc::RecvTimeoutError::Disconnected) => return Ok(()),
        }
    }
}

const MAX_HEADER: u64 = 32768;

// Browser uploads normally include Content-Length. Other API clients
// may use chunked requests. Bound the chunk header and never allocate a
// block proportional to a client-supplied length.
struct Chunked<R> {
    input: R,
    remaining: u64,
    ended: bool,
}
impl<R: BufRead> Read for Chunked<R> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        if self.ended || buf.is_empty() {
            return Ok(0);
        }
        if self.remaining == 0 {
            let mut line = vec![];
            self.input
                .by_ref()
                .take(8192)
                .read_until(b'\n', &mut line)?;
            let Ok(httparse::Status::Complete((offset, size))) = httparse::parse_chunk_size(&line)
            else {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "invalid chunk header",
                ));
            };
            if offset != line.len() {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "invalid chunk line",
                ));
            }
            self.remaining = size;
            if size == 0 {
                let mut trailer = self.input.by_ref().take(MAX_HEADER);
                loop {
                    line.clear();
                    if trailer.read_until(b'\n', &mut line)? == 0 {
                        return Err(io::ErrorKind::UnexpectedEof.into());
                    }
                    if line == b"\r\n" {
                        break;
                    }
                }
                self.ended = true;
                return Ok(0);
            }
        }
        let count = buf.len().min(self.remaining as usize);
        let n = self.input.read(&mut buf[..count])?;
        if n == 0 {
            return Err(io::ErrorKind::UnexpectedEof.into());
        }
        self.remaining -= n as u64;
        if self.remaining == 0 {
            let mut delim = [0; 2];
            self.input.read_exact(&mut delim)?;
            if delim != *b"\r\n" {
                return Err(io::Error::new(
                    io::ErrorKind::InvalidData,
                    "invalid chunk delimiter",
                ));
            }
        }
        Ok(n)
    }
}

fn handle(mut socket: TcpStream, core: &Arc<Core>) -> io::Result<()> {
    socket.set_read_timeout(Some(Duration::from_secs(30)))?;
    socket.set_write_timeout(Some(Duration::from_secs(15)))?;
    let mut reader = BufReader::new(socket.try_clone()?);
    let mut header = vec![];
    {
        let mut limited = reader.by_ref().take(MAX_HEADER);
        loop {
            let size = limited.read_until(b'\n', &mut header)?;
            if size == 0 {
                return error(&mut socket, 400, "invalid HTTP request");
            }
            if header.ends_with(b"\r\n\r\n") {
                break;
            }
        }
    }
    let mut headers = [httparse::EMPTY_HEADER; 64];
    let mut req = httparse::Request::new(&mut headers);
    if !matches!(req.parse(&header), Ok(httparse::Status::Complete(_))) {
        return error(&mut socket, 400, "invalid HTTP request");
    }
    let header = |name: &str| {
        req.headers
            .iter()
            .find(|h| h.name.eq_ignore_ascii_case(name))
            .and_then(|h| std::str::from_utf8(h.value).ok())
            .unwrap_or("")
    };
    let path = req.path.unwrap_or("").split('?').next().unwrap_or_default();
    let host = header("Host");
    let origin = header("Origin");
    if (!origin.is_empty() && !origin.eq_ignore_ascii_case(&format!("http://{host}")))
        || header("Sec-Fetch-Site") == "cross-site"
    {
        return error(&mut socket, 403, "cross-origin request denied");
    }
    if socket.local_addr()?.ip().is_loopback() {
        let address = host.split(':').next().unwrap_or("");
        if !(address.eq_ignore_ascii_case("localhost")
            || address
                .parse::<std::net::Ipv4Addr>()
                .is_ok_and(|a| a.is_loopback())
            || host.starts_with("[::1]"))
        {
            return error(&mut socket, 403, "local host required");
        }
    }
    if matches!(
        path,
        "/api/send" | "/api/sendupload" | "/api/ble/mode" | "/api/decide"
    ) && req.method != Some("POST")
    {
        return error(&mut socket, 405, "POST only");
    }
    let Ok(size) = (if header("Content-Length").is_empty() {
        Ok(0)
    } else {
        header("Content-Length").parse::<u64>()
    }) else {
        return error(&mut socket, 400, "invalid content length");
    };
    let encoding = header("Transfer-Encoding");
    let body: Box<dyn Read + Send> = if encoding.is_empty() {
        Box::new(reader.take(size))
    } else if encoding.eq_ignore_ascii_case("chunked") && header("Content-Length").is_empty() {
        Box::new(Chunked {
            input: reader,
            remaining: 0,
            ended: false,
        })
    } else {
        return error(&mut socket, 400, "invalid body framing");
    };
    if header("Expect").eq_ignore_ascii_case("100-continue") {
        socket.write_all(b"HTTP/1.1 100 Continue\r\n\r\n")?;
    }
    let value = match path {
        "/api/info" => {
            let cfg = core.config();
            json!({"info":discovery::info(&cfg),"ble":core.radio_info(),
                "config":{"receiveDir":cfg["folder"],"autoAccept":cfg["auto_accept"]}})
        }
        "/api/devices" => json!(core.peers()),
        "/api/tasks" => json!(core.tasks()),
        "/api/pending" => json!(core.pending().iter().map(incoming).collect::<Vec<_>>()),
        "/api/events" => return events(&mut socket, core),
        "/api/sendupload" => {
            let Ok(boundary) = multer::parse_boundary(header("Content-Type")) else {
                return error(&mut socket, 400, "missing multipart boundary");
            };
            let upload = match upload::read(body, boundary) {
                Ok(u) => u,
                Err(e) => return error(&mut socket, 400, &e),
            };
            let files = match files::select(&upload.paths) {
                Ok(v) => v,
                Err(e) => return error(&mut socket, 400, &e.to_string()),
            };
            match core.send(&upload.device, &files, None) {
                Ok(id) => json!({"taskId":id}),
                Err(e) => return error(&mut socket, 500, &e),
            }
        }
        "/api/send" | "/api/ble/mode" | "/api/decide" => {
            if size > 16 << 20 {
                return error(&mut socket, 413, "JSON body too large");
            }
            let mut raw = Vec::new();
            body.take((16 << 20) + 1).read_to_end(&mut raw)?;
            if raw.len() > 16 << 20 {
                return error(&mut socket, 413, "JSON body too large");
            }
            if encoding.is_empty() && raw.len() as u64 != size {
                return error(&mut socket, 400, "incomplete JSON body");
            }
            let Ok(req) = serde_json::from_slice::<Value>(&raw) else {
                return error(&mut socket, 400, "invalid JSON");
            };
            match path {
                "/api/ble/mode" => {
                    if let Err(e) =
                        core.configure(s(&req, "backend"), s(&req, "mode"), s(&req, "stack"))
                    {
                        return error(&mut socket, 400, &e);
                    }
                    let ble = core.radio_info();
                    json!({"ok":true,"ble":ble,"result":ble})
                }
                "/api/decide" => {
                    let Some(accept) = req["accept"].as_bool() else {
                        return error(&mut socket, 400, "accept must be boolean");
                    };
                    if let Err(e) = core.decide(s(&req, "id"), accept) {
                        return error(&mut socket, 400, &e);
                    }
                    json!({"ok":true})
                }
                _ => {
                    let text = req["text"].as_str().filter(|v| !v.is_empty());
                    let files = if text.is_some() {
                        vec![]
                    } else {
                        let Ok(paths) =
                            serde_json::from_value::<Vec<std::path::PathBuf>>(req["files"].clone())
                        else {
                            return error(&mut socket, 400, "files required");
                        };
                        match files::select(&paths) {
                            Ok(v) => v,
                            Err(e) => return error(&mut socket, 500, &e.to_string()),
                        }
                    };
                    match core.send(s(&req, "device"), &files, text) {
                        Ok(id) => json!({"taskId":id}),
                        Err(e) => return error(&mut socket, 500, &e),
                    }
                }
            }
        }
        _ => return response(&mut socket, 200, "text/html", include_str!("index.html")),
    };
    response(&mut socket, 200, "application/json", &value.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn chunked_body() {
        let read = |input: &[u8]| {
            let mut body = Chunked {
                input,
                remaining: 0,
                ended: false,
            };
            let mut data = vec![];
            body.read_to_end(&mut data).map(|_| data)
        };
        assert_eq!(
            read(b"4\r\npost\r\n2\r\ned\r\n0\r\n\r\n").unwrap(),
            b"posted"
        );
        assert!(read(b"1\r\nx\n").is_err());
        assert!(read(b"ff\r\nx\r\n").is_err());
    }
    #[test]
    fn api_loopback() {
        let core = Core::new(
            json!({"nickname":"My PC","device":"My PC","folder":"out","ble":false,"coap":false}),
        );
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let request = |path: &str, extra: &str| {
            let mut client = TcpStream::connect(addr).unwrap();
            write!(client, "GET {path} HTTP/1.1\r\nHost: {addr}\r\n{extra}\r\n").unwrap();
            handle(listener.accept().unwrap().0, &core).unwrap();
            let mut out = String::new();
            client.read_to_string(&mut out).unwrap();
            out
        };
        assert!(request("/", "").contains("id=\"sendBtn\""));
        let info = request("/api/info", "");
        assert_eq!(
            serde_json::from_str::<Value>(info.split_once("\r\n\r\n").unwrap().1).unwrap()["info"]
                ["nickname"],
            "My PC"
        );
        assert!(request("/api/devices", "").ends_with("[]"));
        assert!(request("/api/send", "").starts_with("HTTP/1.1 405"));
        assert!(
            request("/api/tasks", "Origin: https://unrelated.invalid\r\n")
                .starts_with("HTTP/1.1 403")
        );
    }
}
