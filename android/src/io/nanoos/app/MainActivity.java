package io.nanoos.app;

import android.Manifest;
import android.app.Activity;
import android.app.DownloadManager;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.content.res.ColorStateList;
import android.graphics.Color;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.os.Environment;
import android.os.Handler;
import android.os.Looper;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.view.Window;
import android.view.WindowInsetsController;
import android.webkit.CookieManager;
import android.webkit.DownloadListener;
import android.webkit.JavascriptInterface;
import android.webkit.URLUtil;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceRequest;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.FrameLayout;
import android.widget.ImageView;
import android.widget.LinearLayout;
import android.widget.ProgressBar;
import android.widget.TextView;
import android.widget.Toast;

import java.io.File;
import java.net.HttpURLConnection;
import java.net.Inet4Address;
import java.net.InetAddress;
import java.net.NetworkInterface;
import java.net.URL;
import java.net.URLDecoder;
import java.util.Enumeration;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

public class MainActivity extends Activity {
    private static final int REQ_NOTIF = 1001;
    private static final int REQ_FILE_CHOOSER = 1002;
    private static final String BASE_URL = "http://127.0.0.1:" + NanoService.PORT + "/";

    private static final int COLOR_DARK_BG = Color.parseColor("#09090b");
    private static final int COLOR_DARK_SURF = Color.parseColor("#18181d");
    private static final int COLOR_DARK_BORDER = Color.parseColor("#27272e");
    private static final int COLOR_LIGHT_BG = Color.parseColor("#f4f5f7");
    private static final int COLOR_TEXT_LIGHT = Color.parseColor("#f4f4f6");
    private static final int COLOR_MUTED = Color.parseColor("#8e909c");
    private static final int COLOR_ACCENT = Color.parseColor("#3b82f6");
    private static final int COLOR_DANGER = Color.parseColor("#f43f5e");

    private FrameLayout rootFrame;
    private LinearLayout fallbackBar;
    private View fallbackDivider;
    private WebView webView;
    private LinearLayout splashOverlay;
    private ProgressBar splashSpinner;
    private TextView splashStatus;
    private LinearLayout splashErrorActions;
    private TextView barStatusText;
    private Button btnBarPassword;
    private Button btnBarLan;
    private Button btnBarExit;
    private Button btnSplashRetry;
    private Button btnSplashExit;

    private Handler mainHandler;
    private ValueCallback<Uri[]> filePathCallback;
    private boolean pageLoaded = false;
    private boolean uiTookOverChrome = false;

    private String str(int resId) {
        return NanoService.localizedResources(this).getString(resId);
    }

    private String str(int resId, Object... args) {
        return NanoService.localizedResources(this).getString(resId, args);
    }

    private void refreshLocalizedChrome() {
        if (btnBarPassword != null) btnBarPassword.setText(str(R.string.btn_password));
        if (btnBarLan != null) btnBarLan.setText(str(R.string.btn_lan));
        if (btnBarExit != null) btnBarExit.setText(str(R.string.btn_exit));
        if (btnSplashRetry != null) btnSplashRetry.setText(str(R.string.btn_retry_start));
        if (btnSplashExit != null) btnSplashExit.setText(str(R.string.btn_exit));
    }

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        mainHandler = new Handler(Looper.getMainLooper());

        if (Build.VERSION.SDK_INT >= 33) {
            if (checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS) != PackageManager.PERMISSION_GRANTED) {
                requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, REQ_NOTIF);
            }
        }

        buildUI();
        applySystemBars(false);
        startNanoService();
        waitUntilReadyAndLoad();
    }

    private void buildUI() {
        rootFrame = new FrameLayout(this);
        rootFrame.setBackgroundColor(COLOR_DARK_BG);

        LinearLayout contentCol = new LinearLayout(this);
        contentCol.setOrientation(LinearLayout.VERTICAL);
        contentCol.setBackgroundColor(COLOR_DARK_BG);

        // Minimal fallback top bar (automatically hidden once web UI mounts and calls onUiReady)
        fallbackBar = new LinearLayout(this);
        fallbackBar.setOrientation(LinearLayout.HORIZONTAL);
        fallbackBar.setGravity(Gravity.CENTER_VERTICAL);
        fallbackBar.setBackgroundColor(COLOR_DARK_BG);
        fallbackBar.setPadding(dp(12), dp(8), dp(12), dp(8));
        fallbackBar.setVisibility(View.GONE);

        barStatusText = new TextView(this);
        barStatusText.setText("NanoOS :" + NanoService.PORT);
        barStatusText.setTextColor(COLOR_TEXT_LIGHT);
        barStatusText.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14);
        barStatusText.setTypeface(Typeface.create("sans-serif-medium", Typeface.NORMAL));
        fallbackBar.addView(barStatusText, new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

        btnBarPassword = makePillButton(str(R.string.btn_password), false, new View.OnClickListener() {
            @Override
            public void onClick(View v) {
                doCopyPassword();
            }
        });
        fallbackBar.addView(btnBarPassword);
        btnBarLan = makePillButton(str(R.string.btn_lan), false, new View.OnClickListener() {
            @Override
            public void onClick(View v) {
                doCopyLanUrl();
            }
        });
        fallbackBar.addView(btnBarLan);
        btnBarExit = makePillButton(str(R.string.btn_exit), true, new View.OnClickListener() {
            @Override
            public void onClick(View v) {
                doStopAndExit();
            }
        });
        fallbackBar.addView(btnBarExit);

        fallbackDivider = new View(this);
        fallbackDivider.setBackgroundColor(COLOR_DARK_BORDER);
        fallbackDivider.setVisibility(View.GONE);

        contentCol.addView(fallbackBar, new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT));
        contentCol.addView(fallbackDivider, new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, Math.max(1, dp(1))));

        // Full-bleed WebView
        webView = new WebView(this);
        webView.setBackgroundColor(COLOR_DARK_BG);
        webView.setOverScrollMode(View.OVER_SCROLL_NEVER);
        WebSettings ws = webView.getSettings();
        ws.setJavaScriptEnabled(true);
        ws.setDomStorageEnabled(true);
        ws.setDatabaseEnabled(true);
        ws.setAllowFileAccess(true);
        ws.setMediaPlaybackRequiresUserGesture(false);
        ws.setMixedContentMode(WebSettings.MIXED_CONTENT_ALWAYS_ALLOW);

        CookieManager.getInstance().setAcceptCookie(true);
        CookieManager.getInstance().setAcceptThirdPartyCookies(webView, true);

        webView.addJavascriptInterface(new NanoBridge(), "NanoAndroid");

        webView.setWebViewClient(new WebViewClient() {
            @Override
            public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest request) {
                Uri uri = request.getUrl();
                String host = uri.getHost();
                if (host == null || "127.0.0.1".equals(host) || "localhost".equals(host)) {
                    return false;
                }
                startActivity(new Intent(Intent.ACTION_VIEW, uri));
                return true;
            }

            @Override
            public void onPageFinished(WebView view, String url) {
                super.onPageFinished(view, url);
                hideSplashSmoothly();
                // Show subtle fallback bar if a non-app local page (e.g. static site) is opened
                mainHandler.postDelayed(new Runnable() {
                    @Override
                    public void run() {
                        if (!uiTookOverChrome) {
                            fallbackBar.setVisibility(View.VISIBLE);
                            fallbackDivider.setVisibility(View.VISIBLE);
                        }
                    }
                }, 350);
            }
        });

        webView.setWebChromeClient(new WebChromeClient() {
            @Override
            public boolean onShowFileChooser(WebView view, ValueCallback<Uri[]> cb, FileChooserParams params) {
                if (filePathCallback != null) {
                    filePathCallback.onReceiveValue(null);
                }
                filePathCallback = cb;
                try {
                    startActivityForResult(params.createIntent(), REQ_FILE_CHOOSER);
                    return true;
                } catch (Throwable t) {
                    filePathCallback = null;
                    return false;
                }
            }
        });

        webView.setDownloadListener(new DownloadListener() {
            @Override
            public void onDownloadStart(String url, String userAgent, String contentDisposition, String mimeType, long contentLength) {
                enqueueSystemDownload(url, userAgent, contentDisposition, mimeType);
            }
        });

        contentCol.addView(webView, new LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f));
        rootFrame.addView(contentCol, new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));

        // Precision Obsidian Splash Screen (shown cleanly while local core boots)
        splashOverlay = buildSplashOverlay();
        rootFrame.addView(splashOverlay, new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));

        setContentView(rootFrame);
    }

    private LinearLayout buildSplashOverlay() {
        LinearLayout wrap = new LinearLayout(this);
        wrap.setOrientation(LinearLayout.VERTICAL);
        wrap.setGravity(Gravity.CENTER);
        wrap.setBackgroundColor(COLOR_DARK_BG);
        wrap.setPadding(dp(32), dp(32), dp(32), dp(32));

        ImageView logo = new ImageView(this);
        logo.setImageResource(R.drawable.ic_launcher);
        LinearLayout.LayoutParams logoLp = new LinearLayout.LayoutParams(dp(76), dp(76));
        logoLp.bottomMargin = dp(20);
        wrap.addView(logo, logoLp);

        TextView title = new TextView(this);
        title.setText("NanoOS");
        title.setTextColor(COLOR_TEXT_LIGHT);
        title.setTextSize(TypedValue.COMPLEX_UNIT_SP, 24);
        title.setLetterSpacing(-0.02f);
        title.setTypeface(Typeface.create("sans-serif-medium", Typeface.BOLD));
        LinearLayout.LayoutParams titleLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        titleLp.bottomMargin = dp(8);
        wrap.addView(title, titleLp);

        splashStatus = new TextView(this);
        splashStatus.setText(str(R.string.splash_starting));
        splashStatus.setTextColor(COLOR_MUTED);
        splashStatus.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13.5f);
        splashStatus.setGravity(Gravity.CENTER);
        LinearLayout.LayoutParams statusLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        statusLp.bottomMargin = dp(22);
        wrap.addView(splashStatus, statusLp);

        splashSpinner = new ProgressBar(this);
        splashSpinner.setIndeterminate(true);
        splashSpinner.setIndeterminateTintList(ColorStateList.valueOf(COLOR_ACCENT));
        LinearLayout.LayoutParams spLp = new LinearLayout.LayoutParams(dp(26), dp(26));
        wrap.addView(splashSpinner, spLp);

        splashErrorActions = new LinearLayout(this);
        splashErrorActions.setOrientation(LinearLayout.HORIZONTAL);
        splashErrorActions.setGravity(Gravity.CENTER);
        splashErrorActions.setVisibility(View.GONE);
        LinearLayout.LayoutParams actLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        actLp.topMargin = dp(18);

        btnSplashRetry = makePillButton(str(R.string.btn_retry_start), false, new View.OnClickListener() {
            @Override
            public void onClick(View v) {
                splashStatus.setText(str(R.string.splash_retrying));
                splashStatus.setTextColor(COLOR_MUTED);
                splashSpinner.setVisibility(View.VISIBLE);
                splashErrorActions.setVisibility(View.GONE);
                startNanoService();
                waitUntilReadyAndLoad();
            }
        });
        splashErrorActions.addView(btnSplashRetry);
        btnSplashExit = makePillButton(str(R.string.btn_exit), true, new View.OnClickListener() {
            @Override
            public void onClick(View v) {
                doStopAndExit();
            }
        });
        splashErrorActions.addView(btnSplashExit);
        wrap.addView(splashErrorActions, actLp);
        return wrap;
    }

    private void hideSplashSmoothly() {
        if (splashOverlay == null || splashOverlay.getVisibility() != View.VISIBLE) return;
        splashOverlay.animate()
                .alpha(0f)
                .setDuration(220)
                .withEndAction(new Runnable() {
                    @Override
                    public void run() {
                        splashOverlay.setVisibility(View.GONE);
                    }
                })
                .start();
    }

    private Button makePillButton(String label, boolean isDanger, View.OnClickListener onClick) {
        Button b = new Button(this);
        b.setText(label);
        b.setAllCaps(false);
        b.setTextColor(isDanger ? COLOR_DANGER : COLOR_TEXT_LIGHT);
        b.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12.5f);
        b.setTypeface(Typeface.create("sans-serif-medium", Typeface.NORMAL));
        b.setStateListAnimator(null);
        b.setElevation(0f);

        GradientDrawable gd = new GradientDrawable();
        gd.setCornerRadius(dp(10));
        gd.setColor(isDanger ? Color.parseColor("#1ff43f5e") : COLOR_DARK_SURF);
        gd.setStroke(Math.max(1, dp(1)), isDanger ? Color.parseColor("#44f43f5e") : COLOR_DARK_BORDER);
        b.setBackground(gd);

        b.setMinimumWidth(0);
        b.setMinWidth(0);
        b.setMinimumHeight(0);
        b.setMinHeight(0);
        b.setPadding(dp(12), dp(7), dp(12), dp(7));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        lp.leftMargin = dp(6);
        b.setLayoutParams(lp);
        b.setOnClickListener(onClick);
        return b;
    }

    @SuppressWarnings("deprecation")
    private void applySystemBars(boolean isLight) {
        Window w = getWindow();
        if (w == null) return;
        int bg = isLight ? COLOR_LIGHT_BG : COLOR_DARK_BG;
        w.setStatusBarColor(bg);
        w.setNavigationBarColor(bg);
        if (rootFrame != null) rootFrame.setBackgroundColor(bg);
        if (webView != null) webView.setBackgroundColor(bg);

        if (Build.VERSION.SDK_INT >= 30) {
            WindowInsetsController ctrl = w.getInsetsController();
            if (ctrl != null) {
                int mask = WindowInsetsController.APPEARANCE_LIGHT_STATUS_BARS
                        | WindowInsetsController.APPEARANCE_LIGHT_NAVIGATION_BARS;
                ctrl.setSystemBarsAppearance(isLight ? mask : 0, mask);
            }
        } else {
            View decor = w.getDecorView();
            int flags = decor.getSystemUiVisibility();
            if (isLight) {
                flags |= View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR;
                if (Build.VERSION.SDK_INT >= 26) {
                    flags |= View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR;
                }
            } else {
                flags &= ~View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR;
                if (Build.VERSION.SDK_INT >= 26) {
                    flags &= ~View.SYSTEM_UI_FLAG_LIGHT_NAVIGATION_BAR;
                }
            }
            decor.setSystemUiVisibility(flags);
        }
    }

    private final class NanoBridge {
        private boolean isLocalOrigin() {
            if (webView == null) return false;
            final String[] urlHolder = new String[1];
            if (Looper.myLooper() == Looper.getMainLooper()) {
                urlHolder[0] = webView.getUrl();
            } else {
                // JS bridge calls only come from loaded local pages (external links open externally)
                return true;
            }
            String u = urlHolder[0];
            return u != null && (u.startsWith("http://127.0.0.1:") || u.startsWith("http://localhost:"));
        }

        @JavascriptInterface
        public boolean isNativeApp() {
            return true;
        }

        @JavascriptInterface
        public int getPort() {
            return NanoService.PORT;
        }

        @JavascriptInterface
        public String getLanUrl() {
            String ip = getLanIPv4();
            return (ip != null ? "http://" + ip : "http://127.0.0.1") + ":" + NanoService.PORT;
        }

        @JavascriptInterface
        public void onUiReady() {
            mainHandler.post(new Runnable() {
                @Override
                public void run() {
                    uiTookOverChrome = true;
                    if (fallbackBar != null) fallbackBar.setVisibility(View.GONE);
                    if (fallbackDivider != null) fallbackDivider.setVisibility(View.GONE);
                    hideSplashSmoothly();
                }
            });
        }

        @JavascriptInterface
        public void setTheme(final String mode) {
            mainHandler.post(new Runnable() {
                @Override
                public void run() {
                    applySystemBars("light".equalsIgnoreCase(mode));
                }
            });
        }

        @JavascriptInterface
        public String getLang() {
            return NanoService.effectiveLang(MainActivity.this);
        }

        @JavascriptInterface
        public void setLang(final String lang) {
            mainHandler.post(new Runnable() {
                @Override
                public void run() {
                    if (!isLocalOrigin()) return;
                    NanoService.setSavedLang(MainActivity.this, lang);
                    refreshLocalizedChrome();
                    NanoService.refreshNotificationLang();
                }
            });
        }

        @JavascriptInterface
        public void copyPassword() {
            mainHandler.post(new Runnable() {
                @Override
                public void run() {
                    if (isLocalOrigin()) doCopyPassword();
                }
            });
        }

        @JavascriptInterface
        public void copyLanUrl() {
            mainHandler.post(new Runnable() {
                @Override
                public void run() {
                    if (isLocalOrigin()) doCopyLanUrl();
                }
            });
        }

        @JavascriptInterface
        public void openExternalBrowser() {
            mainHandler.post(new Runnable() {
                @Override
                public void run() {
                    if (isLocalOrigin()) {
                        startActivity(new Intent(Intent.ACTION_VIEW, Uri.parse(BASE_URL)));
                    }
                }
            });
        }

        @JavascriptInterface
        public void stopAndExit() {
            mainHandler.post(new Runnable() {
                @Override
                public void run() {
                    if (isLocalOrigin()) doStopAndExit();
                }
            });
        }
    }

    private void doCopyPassword() {
        String pw = NanoService.adminPassword;
        if (pw == null || pw.isEmpty()) {
            pw = NanoService.loadOrCreatePassword(new File(getFilesDir(), "data"));
        }
        copyToClipboard("NanoOS Password", pw);
        Toast.makeText(MainActivity.this, str(R.string.toast_pw_copied), Toast.LENGTH_SHORT).show();
    }

    private void doCopyLanUrl() {
        String ip = getLanIPv4();
        String addr = (ip != null ? "http://" + ip : "http://127.0.0.1") + ":" + NanoService.PORT;
        copyToClipboard("NanoOS URL", addr);
        Toast.makeText(MainActivity.this, str(R.string.toast_lan_copied, addr), Toast.LENGTH_SHORT).show();
    }

    private void doStopAndExit() {
        Intent stop = new Intent(MainActivity.this, NanoService.class);
        stop.setAction(NanoService.ACTION_STOP);
        startService(stop);
        finish();
    }

    private int dp(int v) {
        return (int) TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, v, getResources().getDisplayMetrics());
    }

    private void startNanoService() {
        Intent svc = new Intent(this, NanoService.class);
        svc.setAction(NanoService.ACTION_START);
        if (Build.VERSION.SDK_INT >= 26) {
            startForegroundService(svc);
        } else {
            startService(svc);
        }
    }

    private void waitUntilReadyAndLoad() {
        new Thread(new Runnable() {
            @Override
            public void run() {
                for (int i = 0; i < 40; i++) {
                    if (isHealthOK()) {
                        mainHandler.post(new Runnable() {
                            @Override
                            public void run() {
                                if (!pageLoaded) {
                                    pageLoaded = true;
                                    uiTookOverChrome = false;
                                    webView.loadUrl(BASE_URL);
                                }
                            }
                        });
                        return;
                    }
                    try {
                        Thread.sleep(250);
                    } catch (InterruptedException ignored) {
                        return;
                    }
                }
                mainHandler.post(new Runnable() {
                    @Override
                    public void run() {
                        String err = NanoService.lastError;
                        splashSpinner.setVisibility(View.GONE);
                        splashErrorActions.setVisibility(View.VISIBLE);
                        splashStatus.setTextColor(COLOR_DANGER);
                        splashStatus.setText(err != null && !err.isEmpty() ? err : str(R.string.splash_timeout));
                    }
                });
            }
        }).start();
    }

    private boolean isHealthOK() {
        HttpURLConnection conn = null;
        try {
            conn = (HttpURLConnection) new URL(BASE_URL + "api/health").openConnection();
            conn.setConnectTimeout(500);
            conn.setReadTimeout(500);
            return conn.getResponseCode() == 200;
        } catch (Throwable ignored) {
            return false;
        } finally {
            if (conn != null) conn.disconnect();
        }
    }

    private void enqueueSystemDownload(String url, String userAgent, String contentDisposition, String mimeType) {
        try {
            String filename = extractUtf8Filename(contentDisposition);
            if (filename == null || filename.isEmpty()) {
                filename = URLUtil.guessFileName(url, contentDisposition, mimeType);
            }
            filename = filename.replaceAll("[\\\\/:*?\"<>|]", "_");

            DownloadManager.Request req = new DownloadManager.Request(Uri.parse(url));
            String cookie = CookieManager.getInstance().getCookie(url);
            if (cookie != null && !cookie.isEmpty()) {
                req.addRequestHeader("Cookie", cookie);
            }
            if (userAgent != null && !userAgent.isEmpty()) {
                req.addRequestHeader("User-Agent", userAgent);
            }
            if (mimeType != null && !mimeType.isEmpty()) {
                req.setMimeType(mimeType);
            }
            req.setTitle(filename);
            req.setDescription(str(R.string.dl_desc));
            req.setNotificationVisibility(DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED);
            if (Build.VERSION.SDK_INT >= 29) {
                req.setDestinationInExternalPublicDir(Environment.DIRECTORY_DOWNLOADS, filename);
            } else {
                req.setDestinationInExternalFilesDir(this, Environment.DIRECTORY_DOWNLOADS, filename);
            }

            DownloadManager dm = (DownloadManager) getSystemService(DOWNLOAD_SERVICE);
            if (dm != null) {
                dm.enqueue(req);
                Toast.makeText(this, str(R.string.toast_dl_queued, filename), Toast.LENGTH_LONG).show();
            }
        } catch (Throwable t) {
            Toast.makeText(this, str(R.string.toast_dl_failed, String.valueOf(t.getMessage())), Toast.LENGTH_LONG).show();
            try {
                startActivity(new Intent(Intent.ACTION_VIEW, Uri.parse(url)));
            } catch (Throwable ignored) {}
        }
    }

    private static String extractUtf8Filename(String cd) {
        if (cd == null || cd.isEmpty()) return null;
        try {
            Matcher m = Pattern.compile("filename\\*=UTF-8''([^;\\s]+)", Pattern.CASE_INSENSITIVE).matcher(cd);
            if (m.find()) {
                return URLDecoder.decode(m.group(1), "UTF-8");
            }
            Matcher m2 = Pattern.compile("filename=\"([^\"]+)\"", Pattern.CASE_INSENSITIVE).matcher(cd);
            if (m2.find()) {
                return m2.group(1);
            }
        } catch (Throwable ignored) {}
        return null;
    }

    private void copyToClipboard(String label, String text) {
        ClipboardManager cm = (ClipboardManager) getSystemService(Context.CLIPBOARD_SERVICE);
        if (cm != null) {
            cm.setPrimaryClip(ClipData.newPlainText(label, text));
        }
    }

    private static String getLanIPv4() {
        try {
            Enumeration<NetworkInterface> ifs = NetworkInterface.getNetworkInterfaces();
            while (ifs != null && ifs.hasMoreElements()) {
                NetworkInterface ni = ifs.nextElement();
                if (!ni.isUp() || ni.isLoopback()) continue;
                Enumeration<InetAddress> addrs = ni.getInetAddresses();
                while (addrs.hasMoreElements()) {
                    InetAddress a = addrs.nextElement();
                    if (a instanceof Inet4Address && !a.isLoopbackAddress()) {
                        return a.getHostAddress();
                    }
                }
            }
        } catch (Throwable ignored) {}
        return null;
    }

    @Override
    protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        super.onActivityResult(requestCode, resultCode, data);
        if (requestCode == REQ_FILE_CHOOSER && filePathCallback != null) {
            Uri[] res = WebChromeClient.FileChooserParams.parseResult(resultCode, data);
            filePathCallback.onReceiveValue(res);
            filePathCallback = null;
        }
    }

    @Override
    public void onBackPressed() {
        if (webView != null && webView.canGoBack()) {
            webView.goBack();
            return;
        }
        moveTaskToBack(true);
    }
}
