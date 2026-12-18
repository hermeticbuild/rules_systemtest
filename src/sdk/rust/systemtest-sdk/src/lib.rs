//! Rust SDK for systemtest plugins and runner extensions.
//!
//! One binary can play both roles:
//!
//! * [`serve_backend`] serves a tonic `CoordinatorPlugin` on a Unix socket
//!   (the `systemtest_plugin` role).
//! * [`serve_runner_ext`] serves the runner<->extension protocol on the
//!   inherited fd pair (fd 3 = requests, fd 4 = responses) using the same
//!   length-prefixed framing as the Go `wire` package: per frame,
//!   `uvarint(len(body)) || body`, with a 16 MiB body cap.
//! * [`run`] picks the role from argv: `serve-runner-ext` or `serve-backend`.

use std::fs::File;
use std::io::{self, BufReader, Read, Write};
use std::os::fd::FromRawFd;
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, anyhow, bail};
use prost::Message;
use tokio::net::UnixListener;
use tokio_stream::wrappers::UnixListenerStream;
use tonic::transport::Server;

pub use systemtest_proto::systemtest::v1;
use systemtest_proto::systemtest::v1::{
    BeginExtRequest, BeginExtResponse, DescribeExtResponse, EndExtRequest, EndExtResponse,
    FixtureDescription, PreExtResponse, RunnerExtError, RunnerExtRequest, RunnerExtResponse,
    coordinator_plugin_server::{CoordinatorPlugin, CoordinatorPluginServer},
    runner_ext_request, runner_ext_response,
};

/// Runner<->extension protocol version this SDK speaks.
pub const PROTOCOL_VERSION: u32 = 1;

/// Maximum frame body size (16 MiB); must equal Go `wire.MaxFrameSize`.
pub const MAX_FRAME_SIZE: u64 = 16 << 20;

/// Subcommand selecting the backend (`CoordinatorPlugin`) role.
pub const SUBCOMMAND_BACKEND: &str = "serve-backend";
/// Subcommand selecting the runner-extension role.
pub const SUBCOMMAND_RUNNER_EXT: &str = "serve-runner-ext";

// ---------------------------------------------------------------------------
// Framing (byte-compatible with Go `wire`)
// ---------------------------------------------------------------------------

/// Encodes `m` as one frame: uvarint(len) || body.
pub fn encode_frame<M: Message>(m: &M) -> Result<Vec<u8>> {
    let body_len = m.encoded_len();
    if body_len as u64 > MAX_FRAME_SIZE {
        bail!("frame of {body_len} bytes exceeds max {MAX_FRAME_SIZE}");
    }
    let mut frame = Vec::with_capacity(10 + body_len);
    prost::encoding::encode_varint(body_len as u64, &mut frame);
    m.encode(&mut frame)?;
    Ok(frame)
}

/// Writes `m` as one frame with a single `write_all`.
pub fn write_msg<W: Write, M: Message>(w: &mut W, m: &M) -> Result<()> {
    w.write_all(&encode_frame(m)?)?;
    w.flush()?;
    Ok(())
}

/// Reads a uvarint; `Ok(None)` is a clean EOF before the first byte. Mirrors
/// Go's `binary.ReadUvarint` (at most 10 bytes, overflow is an error).
fn read_uvarint<R: Read>(r: &mut R) -> Result<Option<u64>> {
    let mut x: u64 = 0;
    let mut shift = 0u32;
    for i in 0..10 {
        let mut b = [0u8; 1];
        match r.read_exact(&mut b) {
            Ok(()) => {}
            Err(e) if e.kind() == io::ErrorKind::UnexpectedEof => {
                if i == 0 {
                    return Ok(None);
                }
                return Err(anyhow!("unexpected EOF in length prefix"));
            }
            Err(e) => return Err(e.into()),
        }
        if b[0] < 0x80 {
            if i == 9 && b[0] > 1 {
                bail!("length prefix overflows u64");
            }
            return Ok(Some(x | (u64::from(b[0]) << shift)));
        }
        x |= u64::from(b[0] & 0x7f) << shift;
        shift += 7;
    }
    bail!("length prefix overflows u64")
}

/// Reads one frame. `Ok(None)` is a clean EOF before any byte of the frame;
/// EOF mid-frame is an error.
pub fn read_msg<R: Read, M: Message + Default>(r: &mut R) -> Result<Option<M>> {
    let Some(n) = read_uvarint(r)? else {
        return Ok(None);
    };
    if n > MAX_FRAME_SIZE {
        bail!("frame length {n} exceeds max {MAX_FRAME_SIZE}");
    }
    let mut body = vec![0u8; n as usize];
    r.read_exact(&mut body)
        .context("unexpected EOF in frame body")?;
    Ok(Some(M::decode(body.as_slice()).context("unmarshal")?))
}

// ---------------------------------------------------------------------------
// Runner extension
// ---------------------------------------------------------------------------

/// What an extension reports from `describe`.
#[derive(Clone, Debug, Default)]
pub struct Description {
    pub name: String,
    pub version: String,
    /// Exact schema tokens; empty = always-on.
    pub consumes: Vec<String>,
}

/// Result of `begin`: contributions to the test invocation.
#[derive(Clone, Debug, Default)]
pub struct BeginResult {
    pub env: std::collections::BTreeMap<String, String>,
    pub argv_prefix: Vec<String>,
    pub endpoints: Vec<v1::ResolvedEndpoint>,
}

/// A runner extension. Calls are serial; an `Err` is sent to the runner as a
/// `RunnerExtError`.
pub trait RunnerExtension {
    fn describe(&mut self) -> Result<Description>;
    /// Returns the replacement fixture description (may be the input).
    fn pre(&mut self, fixture: FixtureDescription) -> Result<FixtureDescription>;
    fn begin(&mut self, req: BeginExtRequest) -> Result<BeginResult>;
    fn end(&mut self, req: EndExtRequest) -> Result<()>;
}

/// Serves `ext` on fd 3 (requests) / fd 4 (responses) until fd 3 reaches EOF.
pub fn serve_runner_ext<E: RunnerExtension>(ext: E) -> Result<()> {
    // SAFETY: the runner contract hands the extension fds 3 and 4; we take
    // ownership of each exactly once, here.
    let (req, resp) = unsafe { (File::from_raw_fd(3), File::from_raw_fd(4)) };
    serve_io(ext, BufReader::new(req), resp)
}

/// Transport-independent core of [`serve_runner_ext`].
pub fn serve_io<E: RunnerExtension, R: Read, W: Write>(
    mut ext: E,
    mut input: R,
    mut output: W,
) -> Result<()> {
    loop {
        let req: RunnerExtRequest = match read_msg(&mut input) {
            Ok(Some(r)) => r,
            Ok(None) => return Ok(()), // runner closed the pipe
            Err(e) => {
                eprintln!("systemtest-sdk: read: {e:#}");
                return Err(e);
            }
        };
        let mut resp = RunnerExtResponse {
            request_id: req.request_id,
            ..Default::default()
        };
        match dispatch(&mut ext, req) {
            Ok(body) => resp.body = Some(body),
            Err(e) => {
                resp.error = Some(RunnerExtError {
                    message: format!("{e:#}"),
                    retryable: false,
                })
            }
        }
        if let Err(e) = write_msg(&mut output, &resp) {
            eprintln!("systemtest-sdk: write: {e:#}");
            return Err(e);
        }
    }
}

fn dispatch<E: RunnerExtension>(
    ext: &mut E,
    req: RunnerExtRequest,
) -> Result<runner_ext_response::Body> {
    use runner_ext_request::Body as Req;
    use runner_ext_response::Body as Resp;
    match req.body {
        Some(Req::Describe(d)) => {
            if d.protocol_version != PROTOCOL_VERSION {
                bail!(
                    "unsupported protocol version {} (extension speaks {PROTOCOL_VERSION})",
                    d.protocol_version
                );
            }
            let d = ext.describe()?;
            Ok(Resp::Describe(DescribeExtResponse {
                name: d.name,
                version: d.version,
                consumes: d.consumes,
                protocol_version: PROTOCOL_VERSION,
            }))
        }
        Some(Req::Pre(p)) => {
            let fx = ext.pre(p.fixture.unwrap_or_default())?;
            Ok(Resp::Pre(PreExtResponse { fixture: Some(fx) }))
        }
        Some(Req::Begin(b)) => {
            let r = ext.begin(b)?;
            Ok(Resp::Begin(BeginExtResponse {
                env: r.env,
                argv_prefix: r.argv_prefix,
                endpoints: r.endpoints,
            }))
        }
        Some(Req::End(e)) => {
            ext.end(e)?;
            Ok(Resp::End(EndExtResponse {}))
        }
        None => bail!("request has no body"),
    }
}

// ---------------------------------------------------------------------------
// Backend (CoordinatorPlugin)
// ---------------------------------------------------------------------------

/// Serves `plugin` on the Unix socket at `socket` until the server exits.
/// Builds its own tokio runtime, so call it from synchronous code.
pub fn serve_backend<P: CoordinatorPlugin>(plugin: P, socket: impl AsRef<Path>) -> Result<()> {
    let rt = tokio::runtime::Runtime::new().context("creating tokio runtime")?;
    rt.block_on(serve_backend_async(plugin, socket.as_ref()))
}

async fn serve_backend_async<P: CoordinatorPlugin>(plugin: P, socket: &Path) -> Result<()> {
    if let Some(parent) = socket.parent() {
        std::fs::create_dir_all(parent)
            .with_context(|| format!("creating plugin socket dir {parent:?}"))?;
    }
    let _ = std::fs::remove_file(socket);

    let listener = UnixListener::bind(socket)
        .with_context(|| format!("binding plugin socket at {socket:?}"))?;
    let incoming = UnixListenerStream::new(listener);

    Server::builder()
        .add_service(CoordinatorPluginServer::new(plugin))
        .serve_with_incoming(incoming)
        .await
        .context("plugin server exited")?;
    Ok(())
}

// ---------------------------------------------------------------------------
// Combined-binary dispatch
// ---------------------------------------------------------------------------

/// Which role argv selected.
#[derive(Debug, PartialEq, Eq)]
pub enum Mode {
    Backend { socket: PathBuf },
    RunnerExt,
}

/// Parses argv (without argv[0]). `serve-runner-ext` selects the extension;
/// `serve-backend` (optional, for compatibility with the coordinator's plain
/// `--socket <path>` invocation) selects the backend and requires
/// `--socket <path>` / `--socket=<path>`.
pub fn parse_mode<I: IntoIterator<Item = String>>(args: I) -> Result<Mode> {
    let mut args = args.into_iter().peekable();
    match args.peek().map(String::as_str) {
        Some(SUBCOMMAND_RUNNER_EXT) => return Ok(Mode::RunnerExt),
        Some(SUBCOMMAND_BACKEND) => {
            args.next();
        }
        _ => {}
    }
    let mut socket = None;
    while let Some(a) = args.next() {
        if a == "--socket" {
            socket = Some(
                args.next()
                    .ok_or_else(|| anyhow!("--socket needs a value"))?,
            );
        } else if let Some(v) = a.strip_prefix("--socket=") {
            socket = Some(v.to_string());
        } else {
            bail!(
                "unexpected argument {a:?}; usage: [{SUBCOMMAND_BACKEND}] --socket <path> | {SUBCOMMAND_RUNNER_EXT}"
            );
        }
    }
    let socket = socket.ok_or_else(|| {
        anyhow!("usage: [{SUBCOMMAND_BACKEND}] --socket <path> | {SUBCOMMAND_RUNNER_EXT}")
    })?;
    Ok(Mode::Backend {
        socket: socket.into(),
    })
}

/// Entry point for a combined binary: dispatches on argv to
/// [`serve_backend`] or [`serve_runner_ext`].
pub fn run<P: CoordinatorPlugin, E: RunnerExtension>(plugin: P, ext: E) -> Result<()> {
    match parse_mode(std::env::args().skip(1))? {
        Mode::Backend { socket } => serve_backend(plugin, socket),
        Mode::RunnerExt => serve_runner_ext(ext),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // Golden bytes shared with Go's wire_test.go (TestGoldenFrames).
    const GOLDEN_DESCRIBE_REQ: [u8; 7] = [0x06, 0x08, 0x07, 0x12, 0x02, 0x08, 0x01];

    fn describe_req() -> RunnerExtRequest {
        RunnerExtRequest {
            request_id: 7,
            body: Some(runner_ext_request::Body::Describe(v1::DescribeExtRequest {
                protocol_version: 1,
            })),
        }
    }

    #[test]
    fn golden_frame_matches_go() {
        assert_eq!(encode_frame(&describe_req()).unwrap(), GOLDEN_DESCRIBE_REQ);
        let got: RunnerExtRequest = read_msg(&mut &GOLDEN_DESCRIBE_REQ[..]).unwrap().unwrap();
        assert_eq!(got, describe_req());
    }

    #[test]
    fn multibyte_prefix_matches_go() {
        // 300 'a' name => body = 0a ac 02 + 300 bytes = 303 => prefix af 02.
        let m = DescribeExtResponse {
            name: "a".repeat(300),
            ..Default::default()
        };
        let f = encode_frame(&m).unwrap();
        assert_eq!(&f[..2], &[0xaf, 0x02]);
        assert_eq!(f.len(), 2 + 303);
        let back: DescribeExtResponse = read_msg(&mut f.as_slice()).unwrap().unwrap();
        assert_eq!(back, m);
    }

    #[test]
    fn eof_semantics() {
        assert!(
            read_msg::<_, RunnerExtRequest>(&mut &[][..])
                .unwrap()
                .is_none()
        );
        // Torn body and torn prefix are errors, not clean EOF.
        assert!(read_msg::<_, RunnerExtRequest>(&mut &[10u8, 1, 2, 3][..]).is_err());
        assert!(read_msg::<_, RunnerExtRequest>(&mut &[0x80u8][..]).is_err());
    }

    #[test]
    fn oversize_rejected() {
        let mut buf = Vec::new();
        prost::encoding::encode_varint(MAX_FRAME_SIZE + 1, &mut buf);
        assert!(read_msg::<_, RunnerExtRequest>(&mut buf.as_slice()).is_err());
        // Exactly at the cap is accepted as a length (body then torn).
        let mut ok = Vec::new();
        prost::encoding::encode_varint(MAX_FRAME_SIZE, &mut ok);
        let e = read_msg::<_, RunnerExtRequest>(&mut ok.as_slice()).unwrap_err();
        assert!(!format!("{e:#}").contains("exceeds max"));
    }

    struct Fake;
    impl RunnerExtension for Fake {
        fn describe(&mut self) -> Result<Description> {
            Ok(Description {
                name: "fake".into(),
                ..Default::default()
            })
        }
        fn pre(&mut self, f: FixtureDescription) -> Result<FixtureDescription> {
            Ok(f)
        }
        fn begin(&mut self, _: BeginExtRequest) -> Result<BeginResult> {
            bail!("nope")
        }
        fn end(&mut self, _: EndExtRequest) -> Result<()> {
            Ok(())
        }
    }

    #[test]
    fn serve_io_round_trip() {
        let mut input = Vec::new();
        write_msg(&mut input, &describe_req()).unwrap();
        write_msg(
            &mut input,
            &RunnerExtRequest {
                request_id: 8,
                body: Some(runner_ext_request::Body::Begin(BeginExtRequest::default())),
            },
        )
        .unwrap();
        let mut out = Vec::new();
        serve_io(Fake, input.as_slice(), &mut out).unwrap();
        let mut r = out.as_slice();
        let a: RunnerExtResponse = read_msg(&mut r).unwrap().unwrap();
        assert_eq!(a.request_id, 7);
        assert!(
            matches!(a.body, Some(runner_ext_response::Body::Describe(d)) if d.name == "fake" && d.protocol_version == 1)
        );
        let b: RunnerExtResponse = read_msg(&mut r).unwrap().unwrap();
        assert_eq!(b.request_id, 8);
        assert!(b.body.is_none());
        assert_eq!(b.error.unwrap().message, "nope");
        assert!(read_msg::<_, RunnerExtResponse>(&mut r).unwrap().is_none());
    }

    #[test]
    fn mode_parsing() {
        let s = |v: &[&str]| v.iter().map(|s| s.to_string()).collect::<Vec<_>>();
        assert_eq!(
            parse_mode(s(&["serve-runner-ext"])).unwrap(),
            Mode::RunnerExt
        );
        let want = Mode::Backend {
            socket: "/x".into(),
        };
        assert_eq!(parse_mode(s(&["--socket", "/x"])).unwrap(), want);
        assert_eq!(
            parse_mode(s(&["serve-backend", "--socket=/x"])).unwrap(),
            want
        );
        assert!(parse_mode(s(&[])).is_err());
        assert!(parse_mode(s(&["--bogus"])).is_err());
    }
}
