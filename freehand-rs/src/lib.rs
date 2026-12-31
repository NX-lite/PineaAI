pub mod acp;
pub mod agent;
pub mod bash;
pub mod config;
pub mod hooks;
pub mod llm;
pub mod mcp;
pub mod transcript;

use std::env;

pub fn cli_main() -> i32 {
    let args: Vec<String> = env::args().skip(1).collect();
    if args.is_empty() {
        print_usage();
        return 2;
    }

    match args[0].as_str() {
        "-V" | "--version" | "version" => {
            println!("pinea-freehand {}", env!("CARGO_PKG_VERSION"));
            0
        }
        "-h" | "--help" | "help" => {
            print_usage();
            0
        }
        "acp" => {
            let rt = match tokio::runtime::Builder::new_multi_thread()
                .enable_all()
                .build()
            {
                Ok(r) => r,
                Err(e) => {
                    eprintln!("failed to start runtime: {e}");
                    return 1;
                }
            };
            rt.block_on(acp::run_acp_stdio())
        }
        "mcp" => {
            let rt = match tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
            {
                Ok(r) => r,
                Err(e) => {
                    eprintln!("failed to start runtime: {e}");
                    return 1;
                }
            };
            rt.block_on(mcp::run_mcp_cli(&args[1..]))
        }
        other => {
            eprintln!("unknown subcommand: {other}");
            print_usage();
            2
        }
    }
}

fn print_usage() {
    eprintln!(
        "pinea-freehand {}\n\
         Usage:\n\
         \tfreehand acp\n\
         \tfreehand mcp tools <server> [<tool>]\n\
         \tfreehand mcp call <server> <tool> ['<json>']\n\
         \tfreehand --version",
        env!("CARGO_PKG_VERSION")
    );
}
