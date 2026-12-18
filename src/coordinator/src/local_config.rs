//! Local coordinator configuration (`config.toml`).
//!
//! Only used by `coordinator_local` to populate the default profile's opaque
//! `config` blob for the Kubernetes plugin. The coordinator deliberately has no
//! kube/YAML library: this module reads the kubeconfig file's bytes and emits
//! JSON; the plugin does all kubeconfig parsing, context selection and
//! minification.
//!
//! The config file is global, found at `$SYSTEMTEST_CONFIG` if set, else
//! `$XDG_CONFIG_HOME/rules_systemtest/config.toml` (default
//! `~/.config/rules_systemtest/config.toml`). `$SYSTEMTEST_CONFIG` is the
//! per-project / per-invocation escape hatch (and how tests point at an
//! explicit config); it should be an absolute path, since a relative one (and
//! relative kubeconfig paths within it) resolve against the coordinator's
//! working directory.
//!
//! ```toml
//! [kubernetes]
//! kubeconfig = "~/.kube/config"   # default: first $KUBECONFIG entry, else ~/.kube/config
//! context = "rules_systemtest"    # default: "rules_systemtest"
//! ```

use std::path::{Path, PathBuf};

use anyhow::{Context, Result};
use serde::Deserialize;

/// Environment variable that overrides the config file location.
pub const CONFIG_ENV: &str = "SYSTEMTEST_CONFIG";

/// Config path relative to the config base dir ($XDG_CONFIG_HOME or ~/.config).
pub const CONFIG_SUBPATH: &str = "rules_systemtest/config.toml";

/// Kube context used when the config does not name one.
pub const DEFAULT_CONTEXT: &str = "rules_systemtest";

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
struct Config {
    #[serde(default)]
    kubernetes: Kubernetes,
}

#[derive(Debug, Default, Deserialize)]
#[serde(deny_unknown_fields)]
struct Kubernetes {
    kubeconfig: Option<String>,
    context: Option<String>,
}

/// The environment inputs that affect config/path resolution, injectable for
/// tests.
#[derive(Debug, Default, Clone)]
pub struct Env {
    /// Value of `$SYSTEMTEST_CONFIG` (explicit config file override).
    pub config: Option<PathBuf>,
    /// Value of `$XDG_CONFIG_HOME`.
    pub xdg_config_home: Option<PathBuf>,
    /// Value of `$KUBECONFIG` (POSIX `:`-separated list).
    pub kubeconfig: Option<String>,
    /// Value of `$HOME`.
    pub home: Option<PathBuf>,
}

impl Env {
    pub fn from_process() -> Self {
        Env {
            config: std::env::var_os(CONFIG_ENV).map(PathBuf::from),
            xdg_config_home: std::env::var_os("XDG_CONFIG_HOME").map(PathBuf::from),
            kubeconfig: std::env::var("KUBECONFIG").ok(),
            home: std::env::var_os("HOME").map(PathBuf::from),
        }
    }
}

/// Builds the default profile's `config` JSON (the Kubernetes plugin's
/// `profile_config`) from the config file and the process environment. See
/// [`k8s_profile_config_with`].
pub fn k8s_profile_config() -> Result<Option<String>> {
    k8s_profile_config_with(&Env::from_process())
}

/// Returns `Ok(None)` when Kubernetes is simply not set up (no config kubeconfig
/// and no default `$KUBECONFIG`/`~/.kube/config`), and `Err` when the user *did*
/// configure something broken: a malformed config, a `$SYSTEMTEST_CONFIG` that
/// cannot be read, or a config-named kubeconfig that cannot be read. The context
/// is not validated here; the plugin does that.
pub fn k8s_profile_config_with(env: &Env) -> Result<Option<String>> {
    let (cfg, config_dir) = load_config(env)?;

    let context = cfg
        .kubernetes
        .context
        .filter(|c| !c.is_empty())
        .unwrap_or_else(|| DEFAULT_CONTEXT.to_string());

    // A config-supplied kubeconfig is explicit: the user named it on purpose, so
    // any failure to read it is a loud error (not silently "k8s not set up").
    if let Some(raw) = cfg.kubernetes.kubeconfig.filter(|p| !p.is_empty()) {
        let expanded = expand_home(&raw, env.home.as_deref())
            .with_context(|| format!("kubeconfig {raw:?} uses ~ but $HOME is unset"))?;
        // Relative paths are resolved against the config file's directory.
        let path = match &config_dir {
            Some(dir) => dir.join(expanded),
            None => expanded,
        };
        let contents = std::fs::read_to_string(&path)
            .with_context(|| format!("reading kubeconfig {path:?} named in the config"))?;
        return Ok(Some(
            serde_json::json!({"kubeconfig": contents, "context": context}).to_string(),
        ));
    }

    // Otherwise fall back to $KUBECONFIG / ~/.kube/config. A missing file here
    // means Kubernetes is not configured on this machine, not an error.
    let Some(path) = fallback_kubeconfig_path(env) else {
        return Ok(None);
    };
    match std::fs::read_to_string(&path) {
        Ok(contents) => Ok(Some(
            serde_json::json!({"kubeconfig": contents, "context": context}).to_string(),
        )),
        Err(_) => Ok(None),
    }
}

/// Loads the config file, returning it plus the directory it lives in (for
/// resolving relative kubeconfig paths). An absent default config is `Ok`
/// (empty); an absent `$SYSTEMTEST_CONFIG`, an unreadable file, or malformed
/// TOML is `Err`.
fn load_config(env: &Env) -> Result<(Config, Option<PathBuf>)> {
    let Some((path, explicit)) = config_path(env) else {
        return Ok((Config::default(), None));
    };
    match std::fs::read_to_string(&path) {
        Ok(text) => {
            let cfg =
                toml::from_str::<Config>(&text).with_context(|| format!("parsing {path:?}"))?;
            Ok((cfg, path.parent().map(Path::to_path_buf)))
        }
        // A missing *default* config just means "not configured"; a missing
        // explicit $SYSTEMTEST_CONFIG is the user pointing at nothing — loud.
        Err(e) if e.kind() == std::io::ErrorKind::NotFound && !explicit => {
            Ok((Config::default(), None))
        }
        Err(e) => Err(e).with_context(|| format!("reading {path:?}")),
    }
}

/// The config file path and whether it was explicitly set via
/// `$SYSTEMTEST_CONFIG`. `None` if no path resolves (no override, no
/// `$XDG_CONFIG_HOME`, no home).
fn config_path(env: &Env) -> Option<(PathBuf, bool)> {
    // An exported-but-empty $SYSTEMTEST_CONFIG means "unset", not "the path ''",
    // consistent with how empty $KUBECONFIG entries are skipped.
    if let Some(p) = env.config.as_ref().filter(|p| !p.as_os_str().is_empty()) {
        return Some((p.clone(), true));
    }
    let base = env
        .xdg_config_home
        .clone()
        .or_else(|| env.home.as_ref().map(|h| h.join(".config")))?;
    Some((base.join(CONFIG_SUBPATH), false))
}

/// The default kubeconfig path when the config names none: the first non-empty
/// `$KUBECONFIG` entry, else `~/.kube/config`. `None` if neither resolves.
fn fallback_kubeconfig_path(env: &Env) -> Option<PathBuf> {
    if let Some(p) = env
        .kubeconfig
        .as_deref()
        .and_then(|v| v.split(':').find(|e| !e.is_empty()))
    {
        return expand_home(p, env.home.as_deref());
    }
    env.home.as_ref().map(|h| h.join(".kube").join("config"))
}

/// Expands a leading `~` / `~/`; `None` if it needs a home dir that is unset.
fn expand_home(p: &str, home: Option<&Path>) -> Option<PathBuf> {
    if p == "~" {
        return home.map(Path::to_path_buf);
    }
    match p.strip_prefix("~/") {
        Some(rest) => home.map(|h| h.join(rest)),
        None => Some(PathBuf::from(p)),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    /// A fresh, empty temp directory removed on drop.
    struct TempDir(PathBuf);

    impl TempDir {
        fn new(tag: &str) -> Self {
            let dir = std::env::temp_dir().join(format!(
                "systemtest-local-config-{tag}-{}-{}",
                std::process::id(),
                uuid::Uuid::new_v4()
            ));
            std::fs::create_dir_all(&dir).unwrap();
            TempDir(dir)
        }
    }

    impl Drop for TempDir {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.0);
        }
    }

    fn parse(json: &str) -> serde_json::Value {
        serde_json::from_str(json).unwrap()
    }

    /// Writes a config.toml into `dir` and returns an Env pointing at it via
    /// `$SYSTEMTEST_CONFIG`, with the given home.
    fn env_with_config(dir: &Path, toml: &str, home: Option<PathBuf>) -> Env {
        let path = dir.join("config.toml");
        std::fs::write(&path, toml).unwrap();
        Env {
            config: Some(path),
            xdg_config_home: None,
            kubeconfig: None,
            home,
        }
    }

    #[test]
    fn config_sets_kubeconfig_and_context() {
        let dir = TempDir::new("cfg");
        let kc = dir.0.join("my-kubeconfig");
        std::fs::write(&kc, "KC-CONTENTS").unwrap();
        let env = env_with_config(
            &dir.0,
            &format!(
                "[kubernetes]\nkubeconfig = {:?}\ncontext = \"mine\"\n",
                kc.to_str().unwrap()
            ),
            None,
        );
        let got = k8s_profile_config_with(&env).unwrap().unwrap();
        assert_eq!(
            parse(&got),
            serde_json::json!({"kubeconfig": "KC-CONTENTS", "context": "mine"})
        );
    }

    #[test]
    fn config_relative_and_tilde_paths() {
        let dir = TempDir::new("rel");
        let home = TempDir::new("home");
        // Relative paths resolve against the config file's directory.
        std::fs::write(dir.0.join("rel-kc"), "REL").unwrap();
        std::fs::write(home.0.join("tilde-kc"), "TILDE").unwrap();

        let env = env_with_config(
            &dir.0,
            "[kubernetes]\nkubeconfig = \"rel-kc\"\n",
            Some(home.0.clone()),
        );
        assert_eq!(
            parse(&k8s_profile_config_with(&env).unwrap().unwrap())["kubeconfig"],
            "REL"
        );

        let env = env_with_config(
            &dir.0,
            "[kubernetes]\nkubeconfig = \"~/tilde-kc\"\n",
            Some(home.0.clone()),
        );
        assert_eq!(
            parse(&k8s_profile_config_with(&env).unwrap().unwrap())["kubeconfig"],
            "TILDE"
        );
    }

    #[test]
    fn xdg_config_home_is_the_default_location() {
        let xdg = TempDir::new("xdg");
        let cfgdir = xdg.0.join("rules_systemtest");
        std::fs::create_dir_all(&cfgdir).unwrap();
        let kc = cfgdir.join("kc");
        std::fs::write(&kc, "FROM-XDG").unwrap();
        std::fs::write(
            cfgdir.join("config.toml"),
            format!("[kubernetes]\nkubeconfig = {:?}\n", kc.to_str().unwrap()),
        )
        .unwrap();
        let env = Env {
            config: None,
            xdg_config_home: Some(xdg.0.clone()),
            kubeconfig: None,
            home: None,
        };
        assert_eq!(
            parse(&k8s_profile_config_with(&env).unwrap().unwrap())["kubeconfig"],
            "FROM-XDG"
        );
    }

    #[test]
    fn no_config_uses_kubeconfig_env_first_entry_and_default_context() {
        let dir = TempDir::new("kcdir");
        let kc = dir.0.join("kc");
        std::fs::write(&kc, "FROM-ENV").unwrap();
        let env = Env {
            config: None,
            xdg_config_home: None,
            // Leading empty entry is skipped; only the first real one is used.
            kubeconfig: Some(format!(":{}:/does/not/exist", kc.display())),
            home: None,
        };
        let got = k8s_profile_config_with(&env).unwrap().unwrap();
        assert_eq!(
            parse(&got),
            serde_json::json!({"kubeconfig": "FROM-ENV", "context": DEFAULT_CONTEXT})
        );
    }

    #[test]
    fn no_config_no_env_falls_back_to_home_kube_config() {
        let home = TempDir::new("home");
        std::fs::create_dir_all(home.0.join(".kube")).unwrap();
        std::fs::write(home.0.join(".kube/config"), "FROM-HOME").unwrap();
        let env = Env {
            config: None,
            xdg_config_home: None,
            kubeconfig: None,
            home: Some(home.0.clone()),
        };
        let got = k8s_profile_config_with(&env).unwrap().unwrap();
        assert_eq!(parse(&got)["kubeconfig"], "FROM-HOME");
        assert_eq!(parse(&got)["context"], DEFAULT_CONTEXT);
    }

    #[test]
    fn nothing_configured_is_none() {
        // No config, no $KUBECONFIG, no home: Kubernetes is simply not set up.
        assert!(k8s_profile_config_with(&Env::default()).unwrap().is_none());
    }

    #[test]
    fn missing_default_kubeconfig_is_none() {
        let env = Env {
            config: None,
            xdg_config_home: None,
            kubeconfig: Some("/does/not/exist".to_string()),
            home: None,
        };
        assert!(k8s_profile_config_with(&env).unwrap().is_none());
    }

    #[test]
    fn malformed_config_is_error() {
        let dir = TempDir::new("bad");
        let env = env_with_config(&dir.0, "[kubernetes\nkubeconfig = ", None);
        assert!(k8s_profile_config_with(&env).is_err());
    }

    #[test]
    fn unknown_config_key_is_error() {
        // A typo'd key must not be silently dropped (matches the plugin's
        // DisallowUnknownFields on the same contract).
        let dir = TempDir::new("unknown");
        let env = env_with_config(&dir.0, "[kubernetes]\nkubeconfigg = \"/x\"\n", None);
        assert!(k8s_profile_config_with(&env).is_err());
    }

    #[test]
    fn explicit_config_file_missing_is_error() {
        // $SYSTEMTEST_CONFIG pointing at a nonexistent file is a loud error.
        let dir = TempDir::new("no-cfg");
        let env = Env {
            config: Some(dir.0.join("config.toml")),
            ..Env::default()
        };
        assert!(k8s_profile_config_with(&env).is_err());
    }

    #[test]
    fn empty_config_override_is_treated_as_unset() {
        // An exported-but-empty $SYSTEMTEST_CONFIG falls back to the default
        // kubeconfig path rather than erroring on the path "".
        let dir = TempDir::new("empty-override");
        let kc = dir.0.join("kc");
        std::fs::write(&kc, "FROM-ENV").unwrap();
        let env = Env {
            config: Some(PathBuf::new()),
            xdg_config_home: None,
            kubeconfig: Some(kc.to_str().unwrap().to_string()),
            home: None,
        };
        assert_eq!(
            parse(&k8s_profile_config_with(&env).unwrap().unwrap())["kubeconfig"],
            "FROM-ENV"
        );
    }

    #[test]
    fn config_context_only_uses_default_kubeconfig_path() {
        // A config that sets only `context` (no kubeconfig) still falls through
        // to the default kubeconfig path, keeping the configured context.
        let dir = TempDir::new("ctx-only");
        let kc = dir.0.join("kc");
        std::fs::write(&kc, "FROM-ENV").unwrap();
        let env = Env {
            config: Some({
                let p = dir.0.join("config.toml");
                std::fs::write(&p, "[kubernetes]\ncontext = \"only\"\n").unwrap();
                p
            }),
            xdg_config_home: None,
            kubeconfig: Some(kc.to_str().unwrap().to_string()),
            home: None,
        };
        let got = k8s_profile_config_with(&env).unwrap().unwrap();
        assert_eq!(parse(&got)["kubeconfig"], "FROM-ENV");
        assert_eq!(parse(&got)["context"], "only");
    }

    #[test]
    fn config_kubeconfig_unreadable_is_error() {
        // A config-named kubeconfig that cannot be read is a loud error, not a
        // silent "k8s not set up" (unlike a missing default path).
        let dir = TempDir::new("explicit-missing");
        let env = env_with_config(
            &dir.0,
            "[kubernetes]\nkubeconfig = \"does-not-exist\"\n",
            None,
        );
        assert!(k8s_profile_config_with(&env).is_err());
    }
}
