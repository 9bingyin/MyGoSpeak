#![deny(unsafe_code)]

use std::env;
use std::path::PathBuf;
use std::process::Command;

fn main() {
    println!("cargo:rerun-if-env-changed=CC");
    if env::var("CARGO_CFG_TARGET_OS").as_deref() != Ok("macos") {
        return;
    }

    // Objective-C @available checks in capture-system-or-process-audio lower to
    // ___isPlatformVersionAtLeast in compiler-rt, which rustc's -nodefaultlibs omits
    // and ThinLTO drops from libstd's weak fallback.
    let cc = env::var("CC").unwrap_or_else(|_| "clang".to_string());
    let Ok(out) = Command::new(&cc).arg("--print-resource-dir").output() else {
        return;
    };
    if !out.status.success() {
        return;
    }

    let dir = PathBuf::from(String::from_utf8_lossy(&out.stdout).trim())
        .join("lib")
        .join("darwin");
    if dir.join("libclang_rt.osx.a").is_file() {
        println!("cargo:rustc-link-search=native={}", dir.display());
        println!("cargo:rustc-link-lib=static:-bundle=clang_rt.osx");
    }
}
