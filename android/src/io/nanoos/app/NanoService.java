package io.nanoos.app;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.os.Build;
import android.os.IBinder;
import android.os.PowerManager;

import java.io.BufferedReader;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.InputStreamReader;
import java.nio.charset.StandardCharsets;
import java.security.SecureRandom;
import java.util.Map;

public class NanoService extends Service {
    public static final String ACTION_START = "io.nanoos.app.START";
    public static final String ACTION_STOP = "io.nanoos.app.STOP";
    public static final int PORT = 8745;

    private static final String CHANNEL_ID = "nanoos_daemon";
    private static final int NOTIF_ID = 8745;

    public static volatile boolean running = false;
    public static volatile String adminPassword = "";
    public static volatile String lastError = "";

    private volatile boolean keepAlive = false;
    private volatile Process nanoProc = null;
    private Thread runnerThread = null;
    private PowerManager.WakeLock wakeLock = null;

    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }

    @Override
    public void onCreate() {
        super.onCreate();
        createNotificationChannel();
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        String act = intent != null ? intent.getAction() : ACTION_START;
        if (ACTION_STOP.equals(act)) {
            stopEngine();
            stopSelf();
            return START_NOT_STICKY;
        }
        startForegroundCompat();
        if (!keepAlive) {
            keepAlive = true;
            acquireWakeLock();
            startEngineThread();
        }
        return START_STICKY;
    }

    @Override
    public void onDestroy() {
        stopEngine();
        super.onDestroy();
    }

    private void startForegroundCompat() {
        Notification notif = buildNotification("运行中 · http://127.0.0.1:" + PORT);
        if (Build.VERSION.SDK_INT >= 29) {
            startForeground(NOTIF_ID, notif, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC);
        } else {
            startForeground(NOTIF_ID, notif);
        }
    }

    private void createNotificationChannel() {
        if (Build.VERSION.SDK_INT >= 26) {
            NotificationChannel ch = new NotificationChannel(
                    CHANNEL_ID,
                    "NanoOS 后台服务",
                    NotificationManager.IMPORTANCE_LOW
            );
            ch.setDescription("保持 NanoOS 本地面板与视频下载服务在后台运行");
            NotificationManager nm = (NotificationManager) getSystemService(NOTIFICATION_SERVICE);
            if (nm != null) {
                nm.createNotificationChannel(ch);
            }
        }
    }

    private Notification buildNotification(String text) {
        int piFlags = PendingIntent.FLAG_UPDATE_CURRENT;
        if (Build.VERSION.SDK_INT >= 23) {
            piFlags |= PendingIntent.FLAG_IMMUTABLE;
        }

        Intent openIntent = new Intent(this, MainActivity.class);
        openIntent.setFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP | Intent.FLAG_ACTIVITY_CLEAR_TOP);
        PendingIntent openPi = PendingIntent.getActivity(this, 0, openIntent, piFlags);

        Intent stopIntent = new Intent(this, NanoService.class);
        stopIntent.setAction(ACTION_STOP);
        PendingIntent stopPi = PendingIntent.getService(this, 1, stopIntent, piFlags);

        Notification.Builder b = (Build.VERSION.SDK_INT >= 26)
                ? new Notification.Builder(this, CHANNEL_ID)
                : new Notification.Builder(this);

        b.setContentTitle("NanoOS 控制台")
                .setContentText(text)
                .setSmallIcon(R.drawable.ic_launcher)
                .setOngoing(true)
                .setContentIntent(openPi)
                .addAction(new Notification.Action.Builder((android.graphics.drawable.Icon) null, "停止服务", stopPi).build());
        return b.build();
    }

    private void acquireWakeLock() {
        try {
            PowerManager pm = (PowerManager) getSystemService(POWER_SERVICE);
            if (pm != null && wakeLock == null) {
                wakeLock = pm.newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "NanoOS::ServerLock");
                wakeLock.acquire();
            }
        } catch (Throwable ignored) {}
    }

    private void releaseWakeLock() {
        try {
            if (wakeLock != null && wakeLock.isHeld()) {
                wakeLock.release();
            }
            wakeLock = null;
        } catch (Throwable ignored) {}
    }

    private void startEngineThread() {
        runnerThread = new Thread(new Runnable() {
            @Override
            public void run() {
                File dataDir = new File(getFilesDir(), "data");
                if (!dataDir.exists()) {
                    dataDir.mkdirs();
                }
                String pw = loadOrCreatePassword(dataDir);
                adminPassword = pw;

                File bin = new File(getApplicationInfo().nativeLibraryDir, "libnano.so");
                if (!bin.exists()) {
                    lastError = "未找到核心引擎: " + bin.getAbsolutePath();
                    running = false;
                    return;
                }

                while (keepAlive) {
                    try {
                        File logFile = new File(dataDir, "nano.log");
                        if (logFile.exists() && logFile.length() > (1024 * 1024)) {
                            File old = new File(dataDir, "nano.log.old");
                            logFile.renameTo(old);
                        }

                        ProcessBuilder pb = new ProcessBuilder(
                                bin.getAbsolutePath(),
                                "serve",
                                "--addr", ":" + PORT,
                                "--data", dataDir.getAbsolutePath(),
                                "--mode", "full"
                        );
                        pb.directory(getFilesDir());
                        pb.redirectErrorStream(true);

                        Map<String, String> env = pb.environment();
                        env.put("NANO_ANDROID", "1");
                        env.put("NANO_LISTEN", ":" + PORT);
                        env.put("NANO_DATA_DIR", dataDir.getAbsolutePath());
                        env.put("NANO_ADMIN_PASSWORD", pw);
                        env.put("HOME", getFilesDir().getAbsolutePath());

                        lastError = "";
                        final Process p = pb.start();
                        nanoProc = p;
                        running = true;
                        // Drain stdout/stderr into nano.log (compatible with Android 7+ / API 24+).
                        final File outLog = logFile;
                        Thread logDrainer = new Thread(new Runnable() {
                            @Override
                            public void run() {
                                byte[] buf = new byte[4096];
                                try (java.io.InputStream is = p.getInputStream();
                                     FileOutputStream fos = new FileOutputStream(outLog, true)) {
                                    int n;
                                    while ((n = is.read(buf)) > 0) {
                                        fos.write(buf, 0, n);
                                    }
                                } catch (Throwable ignored) {}
                            }
                        }, "NanoLogDrainer");
                        logDrainer.setDaemon(true);
                        logDrainer.start();
                        p.waitFor();
                        running = false;
                        nanoProc = null;
                    } catch (Throwable t) {
                        running = false;
                        lastError = t.getClass().getSimpleName() + ": " + t.getMessage();
                    }
                    if (keepAlive) {
                        try {
                            Thread.sleep(1500);
                        } catch (InterruptedException ignored) {
                            break;
                        }
                    }
                }
            }
        }, "NanoEngineRunner");
        runnerThread.start();
    }

    private void stopEngine() {
        keepAlive = false;
        running = false;
        Process p = nanoProc;
        nanoProc = null;
        if (p != null) {
            try {
                p.destroy();
            } catch (Throwable ignored) {}
            if (Build.VERSION.SDK_INT >= 26) {
                try {
                    p.destroyForcibly();
                } catch (Throwable ignored) {}
            }
        }
        if (runnerThread != null) {
            runnerThread.interrupt();
            runnerThread = null;
        }
        releaseWakeLock();
        try {
            stopForeground(true);
        } catch (Throwable ignored) {}
    }

    public static String loadOrCreatePassword(File dataDir) {
        File envFile = new File(dataDir, "nano.env");
        if (envFile.exists()) {
            try (BufferedReader br = new BufferedReader(new InputStreamReader(new FileInputStream(envFile), StandardCharsets.UTF_8))) {
                String line;
                while ((line = br.readLine()) != null) {
                    line = line.trim();
                    if (line.startsWith("NANO_ADMIN_PASSWORD=")) {
                        String v = line.substring("NANO_ADMIN_PASSWORD=".length()).trim();
                        if (!v.isEmpty()) {
                            return v;
                        }
                    }
                }
            } catch (Throwable ignored) {}
        }
        String pw = randomPassword(14);
        String body = "NANO_LISTEN=:" + PORT + "\nNANO_ADMIN_PASSWORD=" + pw + "\n";
        try (FileOutputStream fos = new FileOutputStream(envFile)) {
            fos.write(body.getBytes(StandardCharsets.UTF_8));
        } catch (Throwable ignored) {}
        return pw;
    }

    private static String randomPassword(int len) {
        final String chars = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789";
        SecureRandom rng = new SecureRandom();
        StringBuilder sb = new StringBuilder(len);
        for (int i = 0; i < len; i++) {
            sb.append(chars.charAt(rng.nextInt(chars.length())));
        }
        return sb.toString();
    }
}
