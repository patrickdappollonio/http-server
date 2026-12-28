//! CLI entrypoint for `http-server`.

use std::collections::HashMap;
use std::env;
use std::io::Write;
use std::process::ExitCode;
use std::sync::{Arc, mpsc};
use std::time::Duration;

use http_server::cli::{self, CliAction};
use http_server::server::{self, AsyncStdoutLogger, Server};

const ERROR_PRINT_TIMEOUT: Duration = Duration::from_secs(5);

fn main() -> ExitCode {
    if let Err(err) = run() {
        write_error_with_timeout(&format!("Error: {err}"), ERROR_PRINT_TIMEOUT);
        return ExitCode::FAILURE;
    }
    ExitCode::SUCCESS
}

// Bound stderr writes so a blocked pipe cannot hang process exit.
fn write_error_with_timeout(message: &str, timeout: Duration) {
    let text = format!("{message}\n");
    let (tx, rx) = mpsc::channel();
    match std::thread::Builder::new().spawn(move || {
        let mut stderr = std::io::stderr().lock();
        let _ = stderr.write_all(text.as_bytes());
        let _ = stderr.flush();
        let _ = tx.send(());
    }) {
        Ok(_) => {
            let _ = rx.recv_timeout(timeout);
        }
        Err(_) => {
            let _ = writeln!(std::io::stderr().lock(), "{message}");
        }
    }
}

fn run() -> Result<(), Box<dyn std::error::Error>> {
    let args: Vec<String> = env::args().skip(1).collect();
    let env_map: HashMap<String, String> = env::vars().collect();
    let cwd = env::current_dir()?;

    let mut config = match cli::parse_cli(&args, &env_map, &cwd)? {
        CliAction::Help(text) => {
            print!("{text}");
            return Ok(());
        }
        CliAction::Version(text) => {
            println!("{text}");
            return Ok(());
        }
        CliAction::Run(config) => config,
    };

    config
        .validate()
        .map_err(|err| format!("unable to validate configuration: {err}"))?;

    let redirects = server::load_redirects_if_enabled(&config)
        .map_err(|err| format!("unable to load redirections file: {err}"))?
        .map(|(loaded, _path)| loaded);

    let logger = Arc::new(AsyncStdoutLogger::new());
    let srv = Server::with_loaded_redirects(config, redirects, logger.clone());
    srv.print_startup();

    let runtime = match tokio::runtime::Builder::new_multi_thread()
        .enable_all()
        .build()
    {
        Ok(rt) => rt,
        Err(err) => {
            logger.finish();
            return Err(err.into());
        }
    };
    let result = runtime.block_on(srv.listen_and_serve());
    logger.finish();
    result?;
    Ok(())
}
