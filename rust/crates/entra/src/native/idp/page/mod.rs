//! The pages that a person sees. Every value is escaped where it enters a page.
use super::{EMAIL_CLAIM, NAME_CLAIM, OBJECT_CLAIM, TENANT_CLAIM, secret::opaque, web::Answer};
use crate::{Host, claims::synthetic_domain};
use std::fmt::{Display, Formatter, Result as Written, Write as _};

macro_rules! icon {
    ($shapes:literal) => {
        concat!(
            r#"<svg viewBox="0 0 24 24" aria-hidden="true">"#,
            $shapes,
            "</svg>"
        )
    };
}
const GRID: &str = icon!(r#"<path d="M3 3h7v7H3zM14 3h7v7h-7zM3 14h7v7H3zM14 14h7v7h-7z"/>"#);
const USER: &str = icon!(r#"<circle cx="12" cy="8" r="4"/><path d="M4 21v-1a8 6 0 0 1 16 0v1"/>"#);
const LOCK: &str = icon!(
    r#"<rect x="5" y="10" width="14" height="11" rx="1"/><path d="M8 10V7a4 4 0 0 1 8 0v3M12 14v3"/>"#
);
const ENTER: &str = icon!(r#"<path d="M9 4a9 9 0 1 1 0 16M2 12h13m-5-5 5 5-5 5"/>"#);
const SLIDERS: &str = icon!(
    r#"<path d="M5 3v6m0 4v8M12 3v11m0 4v3M19 3v2m0 4v12"/><circle cx="5" cy="11" r="2"/><circle cx="12" cy="16" r="2"/><circle cx="19" cy="7" r="2"/>"#
);
const INFO: &str = icon!(r#"<circle cx="12" cy="12" r="9"/><path d="M12 11v6m0-10v.5"/>"#);

struct Escaped<'a>(&'a str);

impl Display for Escaped<'_> {
    fn fmt(&self, f: &mut Formatter<'_>) -> Written {
        self.0.chars().try_for_each(|letter| match letter {
            '"' => f.write_str("&#34;"),
            '&' => f.write_str("&amp;"),
            '\'' => f.write_str("&#39;"),
            '+' => f.write_str("&#43;"),
            '<' => f.write_str("&lt;"),
            '>' => f.write_str("&gt;"),
            '\0' => f.write_char('\u{fffd}'),
            _ => f.write_char(letter),
        })
    }
}

/// A line for a shell. A page names the file of the code and never its content.
pub fn code_command(file: &str) -> String {
    if file.is_empty() {
        return String::new();
    }
    format!("cat '{}'", file.replace('\'', r"'\''"))
}

/// What a form of the sign-in asks for after its first page.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Step {
    Password,
    OneTime,
}

/// The public configuration of one enrolled application. It never holds an
/// identity, a session or a request.
pub struct Settings<'a> {
    pub tenant: &'a str,
    pub entity_id: &'a str,
    pub acs: &'a str,
    pub logout_acs: &'a str,
    /// Empty without a link back to the application.
    pub application: &'a str,
    pub issuer: &'a str,
    pub sign_in: &'a str,
    pub sign_out: &'a str,
    pub metadata: &'a str,
    pub fingerprint: String,
    pub certificate_until: String,
    pub run_until: String,
    pub named: bool,
}

/// One form of a sign-in.
#[derive(Default)]
pub struct SignIn<'a> {
    pub origin: &'a str,
    pub tenant: &'a str,
    /// Where the form goes.
    pub sign_in: &'a str,
    pub flow: &'a str,
    /// The enterprise application of a directory-wide sign-in.
    pub name: &'a str,
    /// The origin of an enrolled application, when it is known.
    pub application: &'a str,
    /// The address of the user that can sign in with a password.
    pub account: &'a str,
    pub step: Option<Step>,
    /// The field whose last value was wrong.
    pub wrong: &'a str,
    pub code_command: &'a str,
}

pub enum Page<'a> {
    Settings(Settings<'a>),
    SignIn(SignIn<'a>),
    /// A request that the enrolled application must send again.
    Again {
        application: &'a str,
        parallel: bool,
    },
    /// A request that no application of the directory accounts for.
    Unusable,
    Denied {
        name: &'a str,
    },
    SignedOut {
        name: &'a str,
    },
}

/// Makes the answer with a page. `settings` is the address of the settings of
/// the one application, where there is one.
pub fn answer(page: &Page, settings: &str, host: &Host) -> Result<Answer, String> {
    let nonce = opaque(host)?;
    let (title, subject, class) = match page {
        Page::Settings(page) => ("SAML 設定", page.application, "admin"),
        Page::SignIn(page) if page.name.is_empty() => ("サインイン", page.application, "signin"),
        Page::SignIn(page) => ("サインイン", page.name, "signin"),
        Page::Again { application, .. } => ("サインイン", *application, "signin"),
        Page::Unusable => ("サインイン", "", "signin"),
        Page::Denied { name } => ("サインイン", *name, "signin"),
        Page::SignedOut { name } => ("サインアウト", *name, "signin"),
    };
    let content = match page {
        Page::Settings(page) => page.content(),
        Page::SignIn(page) => dialog(&page.sheet(), settings),
        Page::Again {
            application,
            parallel,
        } => dialog(&again(application, *parallel), settings),
        Page::Unusable => dialog(UNUSABLE, settings),
        Page::Denied { name } => {
            let name = Escaped(name);
            let text = format!(
                "\n<h1>このアプリにはサインインできません</h1>\n\
                 <p>テスト ユーザーが<code>{name}</code>に割り当てられていないか、アプリの SAML 設定が終わっていません。\
                 設定を直してから、アプリからもう一度サインインしてください。</p>\n"
            );
            dialog(&text, settings)
        }
        Page::SignedOut { .. } => dialog(SIGNED_OUT, settings),
    };
    let text = format!(
        include_str!("frame.html"),
        title = title,
        subject = Escaped(subject),
        nonce = nonce,
        style = include_str!("style.css"),
        class = class,
        lock = LOCK,
        content = content,
    );
    let mut answer = Answer::page(text);
    if let Page::SignIn(page) = page {
        answer.sends_to(page.origin);
    }
    answer.policy = format!("; style-src 'nonce-{nonce}'");
    Ok(answer)
}

const SIGNED_OUT: &str = "\n<h1>サインアウトしました</h1>\n\
    <p>このウィンドウを閉じてください。次のサインインでは、ファイルにある現在のコードを入力してください。</p>\n";
const UNUSABLE: &str = "\n<h1>この要求は使用できません</h1>\n\
    <p>要求の発行者 (Issuer) がアプリの識別子 (identifierUris) と違うか、応答の送り先が応答 URL (replyUrls) にありません。\
    フォームの期限が切れたときや、コードを何度も間違えたときも、この画面になります。\
    アプリの設定を確かめてから、アプリからもう一度サインインしてください。</p>\n";

fn again(application: &str, parallel: bool) -> String {
    let limit = if parallel {
        "ログイン数が上限に達した場合は、サインアウトするか最長 5 分待ってください。"
    } else {
        "サインイン中の場合は先にサインアウトしてください。"
    };
    let back = some(application, |application| {
        format!(
            "<div class=\"actions\"><a class=\"link-button\" href=\"{application}/\">アプリに戻る</a></div>"
        )
    });
    format!(
        "\n<h1>サインインをやり直してください</h1>\n\
         <p>この SAML 要求は使用できません。ページを再読み込みした場合や、認証の期限が切れた場合は、\
         アプリからもう一度サインインしてください。</p>\n\
         <p class=\"note\">同じテナントで複数のフォームを開いた場合は、最後に開いたものを使います。{limit}\
         コードの入力回数が上限に達した場合は、テスト環境を再起動します。</p>\n{back}\n"
    )
}

/// Writes something only for a value that is there.
fn some(value: &str, write: impl FnOnce(Escaped) -> String) -> String {
    if value.is_empty() {
        String::new()
    } else {
        write(Escaped(value))
    }
}

fn dialog(sheet: &str, settings: &str) -> String {
    let support = some(settings, |settings| {
        format!(
            "<a class=\"support\" target=\"_blank\" rel=\"noopener noreferrer\" \
             href=\"{settings}\">{SLIDERS}Entra の SAML 設定を確認</a>"
        )
    });
    format!(
        "\n<div class=\"stage\"><main class=\"dialog\">\n<div class=\"sheet\">\n\
         <div class=\"identity\">{LOCK}合成 Entra ID</div>\n{sheet}\n</div>\n{support}\n\
         </main></div>\n"
    )
}

impl Settings<'_> {
    fn content(&self) -> String {
        let if_application = |text: &str| some(self.application, |_| text.into());
        let test_step = some(self.application, |application| {
            format!(
                "\n<li id=\"test\"><h2>シングル サインオンのテスト</h2>\n\
                 <div class=\"test\"><p>アプリを開いて SSO を開始します。</p><a class=\"link-button\" \
                 target=\"_blank\" rel=\"noopener noreferrer\" href=\"{application}/\">アプリを開く</a></div>\n\
                 </li>\n"
            )
        });
        let application = some(self.application, |application| {
            format!(
                "<dt>サインオン URL</dt><dd><code data-setting=\"application\">{application}</code></dd>"
            )
        });
        let name_claim = if self.named {
            format!("<dt>表示名</dt><dd><code data-setting=\"name\">{NAME_CLAIM}</code></dd>")
        } else {
            String::new()
        };
        format!(
            include_str!("settings.html"),
            grid = GRID,
            user = USER,
            lock = LOCK,
            enter = ENTER,
            settings = SLIDERS,
            info = INFO,
            test_entry =
                if_application(&format!("<a href=\"#test\">{ENTER}サインオンのテスト</a>")),
            test_task = if_application(&format!(
                "<a href=\"#test\">{ENTER}このアプリケーションをテストする</a>"
            )),
            test_step = test_step,
            application = application,
            name_claim = name_claim,
            metadata = Escaped(self.metadata),
            entity_id = Escaped(self.entity_id),
            acs = Escaped(self.acs),
            logout_acs = Escaped(self.logout_acs),
            email_claim = EMAIL_CLAIM,
            object_claim = OBJECT_CLAIM,
            tenant_claim = TENANT_CLAIM,
            fingerprint = self.fingerprint,
            certificate_until = self.certificate_until,
            sign_in = Escaped(self.sign_in),
            issuer = Escaped(self.issuer),
            sign_out = Escaped(self.sign_out),
            tenant = Escaped(self.tenant),
            run_until = self.run_until,
        )
    }
}

impl SignIn<'_> {
    fn sheet(&self) -> String {
        let (title, who) = match self.step {
            None => ("サインイン", synthetic_domain(self.tenant)),
            Some(Step::Password) => ("パスワードの入力", self.account.into()),
            Some(Step::OneTime) => ("コードの入力", self.account.into()),
        };
        let about = if self.name.is_empty() {
            some(self.application, |application| {
                format!("<p class=\"note\">接続先　<code>{application}</code></p>")
            })
        } else {
            some(self.name, |name| {
                format!("<p class=\"note\">アプリ　<code data-setting=\"name\">{name}</code></p>")
            })
        };
        let wrong = match self.wrong {
            "code" => {
                "<p role=\"alert\">コードが違います。サインインのたびにコードは変わります。\
                 ファイルを読み直してください。</p>\n"
            }
            "loginfmt" => "<p role=\"alert\">このメールアドレスのユーザーはいません。</p>\n",
            "passwd" => "<p role=\"alert\">パスワードが違います。</p>\n",
            "otc" => "<p role=\"alert\">認証アプリのコードが違います。</p>",
            _ => "",
        };
        let who = Escaped(&who);
        let form = match self.step {
            None => self.first(),
            Some(step) => self.next(step),
        };
        format!(
            "\n<h1>{title}</h1>\n<div class=\"account\">{USER}<div><b>テスト ユーザー</b>\
             <small><code>{who}</code></small></div></div>\n{about}\n{wrong}\n{form}\n"
        )
    }

    fn first(&self) -> String {
        let (title, command) = if self.code_command.is_empty() {
            ("ファイルにある 43 文字のコード", String::new())
        } else {
            let command = format!(
                "<small>コードはこのページを開いた後、ターミナルで次のコマンドを実行すると表示されます。</small>\n\
                 <code>{}</code>\n",
                Escaped(self.code_command)
            );
            ("下のコマンドが表示する 43 文字のコード", command)
        };
        let period = if self.name.is_empty() {
            "コードは最長 2 分間有効です。"
        } else {
            "このフォームは最長 5 分間有効です。"
        };
        let account = some(self.account, |_| {
            format!(
                include_str!("address.html"),
                sign_in = Escaped(self.sign_in),
                flow = Escaped(self.flow)
            )
        });
        format!(
            include_str!("code.html"),
            sign_in = Escaped(self.sign_in),
            flow = Escaped(self.flow),
            title = title,
            command = command,
            period = period,
            account = account,
        )
    }

    fn next(&self, step: Step) -> String {
        let (field, button) = match step {
            Step::Password => (
                "<input name=\"passwd\" aria-label=\"パスワード\" type=\"password\" maxlength=\"128\" \
                 autocomplete=\"off\" required>\n\
                 <small>テスト ユーザーのパスワードです。実際のパスワードは入力しないでください。</small>\n",
                "サインイン",
            ),
            Step::OneTime => (
                "<input name=\"otc\" aria-label=\"認証アプリのコード\" type=\"text\" inputmode=\"numeric\" \
                 maxlength=\"6\" minlength=\"6\" pattern=\"[0-9]{6}\" autocomplete=\"off\" required>\n\
                 <small>認証アプリに表示された 6 桁のコードです。</small>",
                "検証",
            ),
        };
        format!(
            include_str!("step.html"),
            sign_in = Escaped(self.sign_in),
            flow = Escaped(self.flow),
            field = field,
            button = button,
        )
    }
}

/// The form of a run that signs in once.
pub fn once(origin: &str, sign_in: &str, flow: &str) -> Answer {
    let mut answer = Answer::page(format!(
        "<!doctype html>\n\
         <html lang=\"en\"><head><meta charset=\"utf-8\"><title>Local synthetic sign-in</title></head>\n\
         <body><h1>Local synthetic sign-in</h1><p>Use only the one-time code from this disposable fixture.</p>\n\
         <form method=\"post\" action=\"{}\">\n\
         <input type=\"hidden\" name=\"flow\" value=\"{}\">\n\
         <label for=\"code\">One-time synthetic login code</label>\n\
         <input id=\"code\" name=\"code\" type=\"password\" autocomplete=\"off\" required>\n\
         <button type=\"submit\">Sign in synthetic identity</button></form></body></html>",
        Escaped(sign_in),
        Escaped(flow),
    ));
    answer.sends_to(origin);
    answer
}

/// Brings a signed answer to the application through the browser. `origin` is
/// the only place where the form can go.
pub fn back(
    address: &str,
    response: &str,
    relay: Option<&str>,
    origin: &str,
    host: &Host,
) -> Result<Answer, String> {
    let nonce = opaque(host)?;
    let relay = relay.map_or(String::new(), |relay| {
        format!(
            "<input type=\"hidden\" name=\"RelayState\" value=\"{}\">",
            Escaped(relay)
        )
    });
    let mut answer = Answer::page(format!(
        "<!doctype html>\n\
         <html lang=\"en\"><head><meta charset=\"utf-8\"><title>Return to local application</title></head>\n\
         <body><form id=\"return\" method=\"post\" action=\"{}\">\
         <input type=\"hidden\" name=\"SAMLResponse\" value=\"{}\">\n{relay}\n\
         <button type=\"submit\">Continue to local application</button></form>\n\
         <script nonce=\"{nonce}\">document.getElementById('return').submit();</script></body></html>",
        Escaped(address),
        Escaped(response),
    ));
    answer.sends_to(origin);
    answer.policy = format!("; script-src 'nonce-{nonce}'");
    Ok(answer)
}
