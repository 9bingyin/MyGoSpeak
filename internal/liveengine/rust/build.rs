use std::env;
use std::path::PathBuf;

fn shim(source: &str, target_os: &str) -> cc::Build {
    let mut build = cc::Build::new();
    build.file(source).warnings(true).extra_warnings(true);
    if target_os == "linux" && env::var("OPT_LEVEL").as_deref() == Ok("0") {
        // glibc's _FORTIFY_SOURCE requires optimization even in debug builds.
        build.opt_level(1);
    }
    build
}

fn main() {
    println!("cargo:rerun-if-changed=src/ffmpeg/shim.h");
    println!("cargo:rerun-if-changed=src/ffmpeg/shim.c");
    println!("cargo:rerun-if-changed=src/ffmpeg/share_windows.c");
    println!("cargo:rerun-if-changed=src/capture/linux/shim.h");
    println!("cargo:rerun-if-changed=src/capture/linux/shim.c");
    println!("cargo:rerun-if-env-changed=LIVEENGINE_FFMPEG_DIR");

    let target_os = env::var("CARGO_CFG_TARGET_OS").unwrap_or_default();
    let mut ff_build = shim("src/ffmpeg/shim.c", &target_os);

    let ffmpeg_env = env::var("LIVEENGINE_FFMPEG_DIR").ok();
    if let Some(ref ffmpeg_dir) = ffmpeg_env {
        let root = PathBuf::from(ffmpeg_dir);
        ff_build.include(root.join("include"));
    } else {
        for lib in ["libavcodec", "libswscale", "libavutil"] {
            let info = pkg_config::Config::new()
                .cargo_metadata(false)
                .probe(lib)
                .unwrap_or_else(|e| panic!("failed to find {lib} via pkg-config: {e}"));
            for inc in info.include_paths {
                ff_build.include(inc);
            }
        }
    }

    if target_os == "windows" {
        ff_build
            .define("LIVEENGINE_OS_WINDOWS", "1")
            .file("src/ffmpeg/share_windows.c");
    } else if target_os == "linux" {
        ff_build.define("LIVEENGINE_OS_LINUX", "1");
    } else if target_os == "macos" {
        ff_build.define("LIVEENGINE_OS_MACOS", "1");
        println!("cargo:rerun-if-changed=src/capture/camera.m");
        shim("src/capture/camera.m", &target_os)
            .flag("-fobjc-arc")
            .flag("-fobjc-exceptions")
            .compile("liveengine_camera");
        println!("cargo:rustc-link-lib=objc");
        for framework in [
            "CoreFoundation",
            "Foundation",
            "AVFoundation",
            "CoreMedia",
            "CoreVideo",
            "VideoToolbox",
        ] {
            println!("cargo:rustc-link-lib=framework={framework}");
        }
    }

    ff_build.compile("liveengine_ffmpeg_shim");

    if let Some(ref ffmpeg_dir) = ffmpeg_env {
        let root = PathBuf::from(ffmpeg_dir);
        let lib_dir = root.join("lib");
        println!("cargo:rustc-link-search=native={}", lib_dir.display());
        println!("cargo:rustc-link-lib=dylib=avcodec");
        println!("cargo:rustc-link-lib=dylib=swscale");
        println!("cargo:rustc-link-lib=dylib=avutil");
    } else {
        for lib in ["libavcodec", "libswscale", "libavutil"] {
            pkg_config::Config::new()
                .probe(lib)
                .unwrap_or_else(|e| panic!("failed to find {lib} via pkg-config: {e}"));
        }
    }

    if target_os == "linux" {
        let mut cap_build = shim("src/capture/linux/shim.c", &target_os);
        let libs = ["libpipewire-0.3", "x11", "xrandr"];
        // Xrandr.h includes Xrender.h, but xrandr.pc lists xrender privately.
        for lib in libs.into_iter().chain(["xrender"]) {
            let info = pkg_config::Config::new()
                .cargo_metadata(false)
                .probe(lib)
                .unwrap_or_else(|e| panic!("failed to find {lib} via pkg-config: {e}"));
            for inc in info.include_paths {
                cap_build.include(inc);
            }
        }
        cap_build.compile("liveengine_linux_capture");
        for lib in libs {
            pkg_config::Config::new()
                .probe(lib)
                .unwrap_or_else(|e| panic!("failed to find {lib} via pkg-config: {e}"));
        }
    }
}
