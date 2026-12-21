/// Durable send queue for the phone client.
///
/// The problem it solves: on a flaky link a turn either never reaches the
/// server or reaches it without the client noticing. The old code swallowed
/// the error, left the bubble on screen and left the header spinning on
/// "努力回复中" forever. A queue makes the send state explicit and gives the
/// client something to retry from.
///
/// Lifecycle of one entry:
///   queued ──flush──▶ sending ──ack──▶ (dropped)
///                          │
///                          └──fail──▶ queued (backoff) ──5min──▶ failed
///
/// `failed` is terminal until the user taps retry. Every attempt reuses the
/// same `id`, which the server dedupes on, so a resend after a half-delivered
/// request cannot double-post.
library;

import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:path_provider/path_provider.dart';
import 'package:shared_preferences/shared_preferences.dart';

import 'local_store.dart';

/// Backoff ladder in seconds. After the last rung the entry keeps retrying
/// every 5 minutes until it gives up at [kOutboxGiveUpAfter].
const List<int> kOutboxBackoff = [2, 5, 15, 30, 60];
// A reply may legitimately take many minutes now (memory recall alone can
// wait up to 300s, then the model thinks): give a flaky link plenty of time
// before showing the red failed bubble + retry button.
const int kOutboxGiveUpAfter = 900; // seconds -> red bubble + retry button
const int kOutboxMax = 30;

/// Where a pending turn is in its lifecycle.
enum OutboxState { queued, sending, failed }

/// One pending user turn. [id] doubles as the server-side idempotency key.
/// [session] pins the turn to a character package, so a turn for A keeps
/// generating on the server while the phone is viewing B (previously every
/// turn landed on CurrentChar and the two histories cross-contaminated).
class OutboxItem {
  OutboxItem({
    required this.id,
    required this.session,
    required this.text,
    required this.images,
    required this.createdAt,
    this.attempts = 0,
    this.state = OutboxState.queued,
    this.lastError,
    this.nextAttemptAt = 0,
    this.webSearchMode = '',
    this.webSearchQuery = '',
  });

  final String id;
  // Mutable only for the one-time backfill of pre-session queue entries.
  String session;
  final String text;
  /// Absolute paths into the outbox media dir, not data URLs: a 300KB base64
  /// string per pending turn in SharedPreferences is how you stall the main
  /// thread on read.
  final List<String> images;
  DateTime createdAt;
  int attempts;
  OutboxState state;
  String? lastError;
  int nextAttemptAt; // epoch ms; 0 = send immediately

  /// The /web_search command that travels with this turn, if any. Empty mode
  /// means no command: the turn is an ordinary message.
  String webSearchMode;
  String webSearchQuery;

  bool get isImageOnly => text.trim().isEmpty && images.isNotEmpty;

  int get ageSeconds =>
      DateTime.now().difference(createdAt).inSeconds.clamp(0, 1 << 30);

  /// Give up once the entry has been trying for five minutes.
  bool get exhausted =>
      attempts > 0 && ageSeconds >= kOutboxGiveUpAfter && state != OutboxState.sending;

  /// Seconds until the next attempt, or 0 when it is due now.
  int get dueInSeconds {
    final ms = nextAttemptAt - DateTime.now().millisecondsSinceEpoch;
    return ms <= 0 ? 0 : (ms / 1000).ceil();
  }

  Map<String, dynamic> toJson() => {
        'id': id,
        'session': session,
        'text': text,
        'images': images,
        'created_at': createdAt.toIso8601String(),
        'attempts': attempts,
        'state': state.name,
        'last_error': lastError,
        'next_attempt_at': nextAttemptAt,
        'web_search_mode': webSearchMode,
        'web_search_query': webSearchQuery,
      };

  static OutboxItem? fromJson(Map<String, dynamic> j) {
    final id = (j['id'] ?? '').toString();
    if (id.isEmpty) return null;
    return OutboxItem(
      id: id,
      // Pre-session queue entries have no character tag; they belong to the
      // character that was current when the app restarts.
      session: (j['session'] ?? '').toString(),
      text: (j['text'] ?? '').toString(),
      images: ((j['images'] as List?) ?? const []).map((e) => e.toString()).toList(),
      createdAt:
          DateTime.tryParse((j['created_at'] ?? '').toString()) ?? DateTime.now(),
      attempts: (j['attempts'] as num?)?.toInt() ?? 0,
      webSearchMode: (j['web_search_mode'] ?? '').toString(),
      webSearchQuery: (j['web_search_query'] ?? '').toString(),
      state: OutboxState.values.firstWhere(
        (s) => s.name == (j['state'] ?? '').toString(),
        orElse: () => OutboxState.queued,
      ),
      lastError: (j['last_error'] as String?)?.toString(),
      nextAttemptAt: (j['next_attempt_at'] as num?)?.toInt() ?? 0,
    );
  }
}

/// Why a send attempt failed, in the terms the UI should show.
class SendFailure {
  const SendFailure(this.kind, this.message, {this.status});
  final SendKind kind;
  final String message;
  final int? status;

  bool get isAuth => kind == SendKind.auth;
  bool get isRetryable => kind == SendKind.network || kind == SendKind.server;
}

enum SendKind { network, auth, rejected, server, empty, unknown }

/// A send attempt that reached (or failed to reach) the server. The queue only
/// understands this type, so the transport code is free to use whatever client
/// it likes as long as it converts failures on the way out.
class OutboxHttpError implements Exception {
  OutboxHttpError({this.status, this.body, this.cause});
  final int? status;
  final String? body;
  final Object? cause;

  @override
  String toString() =>
      'OutboxHttpError(status: $status, body: $body, cause: $cause)';
}

/// Classify a transport or HTTP failure into something actionable.
SendFailure classifySendError(Object error, {int? status, String? body}) {
  if (status != null) {
    if (status == 401) {
      return SendFailure(SendKind.auth, '登录凭证失效，请在设置里检查 host headers',
          status: status);
    }
    if (status == 403) {
      // TavernLab's own gate answers 401, so a 403 almost always comes from
      // one-api: most commonly "This API key does not have permission to use
      // the model: <alias>". Surface the real reason (and the alias) instead of
      // mislabelling it as an expired login.
      final b = (body ?? '').toLowerCase();
      if (b.contains('permission') ||
          b.contains('model') ||
          b.contains('does not have')) {
        return SendFailure(SendKind.rejected, _cleanBody(body), status: status);
      }
      return SendFailure(SendKind.auth, '登录凭证失效，请在设置里检查 host headers',
          status: status);
    }
    if (status == 413) {
      return const SendFailure(SendKind.rejected, '图片太大（超过 1.5MB 上限）');
    }
    if (status >= 400 && status < 500) {
      // The shim returns a human-readable reason in the body for image
      // failures and upstream rejections; surface it instead of a bare code.
      return SendFailure(SendKind.rejected, _cleanBody(body), status: status);
    }
    final detail = _cleanBody(body);
    return SendFailure(
        SendKind.server,
        '服务器错误 $status${detail == '请求被服务器拒绝' ? '' : '：$detail'}',
        status: status);
  }
  final s = error.toString().toLowerCase();
  if (s.contains('socket') ||
      s.contains('connection') ||
      s.contains('network') ||
      s.contains('timed out') ||
      s.contains('failed host lookup') ||
      s.contains('no route to host')) {
    return const SendFailure(SendKind.network, '网络不可用');
  }
  return SendFailure(SendKind.unknown, '发送失败：$error');
}

String _cleanBody(String? body) {
  if (body == null || body.trim().isEmpty) return '请求被服务器拒绝';
  var s = body.trim();
  // The shim answers errors as JSON (and the streaming path wraps one JSON
  // string inside another), so unwrap a few times to reach the human message.
  for (var i = 0; i < 3; i++) {
    if (!s.startsWith('{')) break;
    try {
      final m = jsonDecode(s);
      if (m is Map && m['error'] != null) {
        s = m['error'].toString();
      } else if (m is Map && m['message'] != null) {
        s = m['message'].toString();
      } else {
        break;
      }
    } catch (_) {
      break; // keep the raw text
    }
  }
  return s.length > 200 ? '${s.substring(0, 200)}…' : s;
}

/// Persisted queue plus the media directory that backs it.
class Outbox {
  Outbox._();

  static final Outbox instance = Outbox._();

  static const _prefsKey = 'outbox.v1';
  static const _dirName = 'tavernlab_outbox';

  final List<OutboxItem> items = [];
  Directory? _dir;
  bool _loaded = false;

  /// Called after any change so the chat list can repaint.
  void Function()? onChanged;

  /// Result of one flush attempt, so the caller can drive the reply stream.
  void Function(OutboxItem item, Object? error, int? status)? onSettled;

  /// Performs the actual HTTP send. Returns null on success or throws.
  Future<void> Function(OutboxItem item)? sender;

  Future<Directory> _mediaDir() async {
    if (_dir != null) return _dir!;
    final base = await getApplicationSupportDirectory();
    final d = Directory('${base.path}/$_dirName');
    if (!await d.exists()) await d.create(recursive: true);
    _dir = d;
    return d;
  }

  /// Store [dataUrl] as a file and return its absolute path. Returns null when
  /// the data URL cannot be decoded.
  Future<String?> stageImage(String dataUrl, String id) async {
    try {
      final comma = dataUrl.indexOf(',');
      if (comma < 0) return null;
      final mime = dataUrl.substring(5, dataUrl.indexOf(';'));
      final bytes = base64.decode(dataUrl.substring(comma + 1));
      final dir = await _mediaDir();
      final ext = mime.contains('/') ? mime.split('/').last : 'jpg';
      final f = File('${dir.path}/$id.$ext');
      await f.writeAsBytes(bytes, flush: true);
      return f.path;
    } catch (_) {
      return null;
    }
  }

  Future<String> asDataUrl(String path) async {
    final bytes = await File(path).readAsBytes();
    final name = path.split('/').last;
    final ext = name.contains('.') ? name.split('.').last.toLowerCase() : 'jpg';
    final mime = switch (ext) {
      'png' => 'image/png',
      'gif' => 'image/gif',
      'webp' => 'image/webp',
      'bmp' => 'image/bmp',
      _ => 'image/jpeg',
    };
    return 'data:$mime;base64,${base64.encode(bytes)}';
  }

  Future<File> _queueFile() async {
    final base = await getApplicationSupportDirectory();
    return File('${base.path}/$_dirName/outbox.json');
  }

  static bool _validQueue(String s) {
    try {
      return jsonDecode(s) is List;
    } catch (_) {
      return false;
    }
  }

  Future<void> load(SharedPreferences prefs) async {
    if (_loaded) return;
    _loaded = true;
    try {
      // Atomic file first (with its .bak), then the legacy SharedPreferences
      // value from older builds (migrated to the file on first load).
      final f = await _queueFile();
      String? raw = await readWithBackup(f, validate: _validQueue);
      var migrated = false;
      if (raw == null) {
        final legacy = prefs.getString(_prefsKey);
        if (legacy != null && legacy.isNotEmpty && _validQueue(legacy)) {
          raw = legacy;
          migrated = true;
        }
      }
      if (raw == null) return;
      final list = jsonDecode(raw) as List;
      items
        ..clear()
        ..addAll(list
            .whereType<Map<String, dynamic>>()
            .map(OutboxItem.fromJson)
            .whereType<OutboxItem>());
      // A process death mid-send leaves `sending` behind; nothing is in flight
      // after a restart, so put those back in the queue.
      for (final it in items) {
        if (it.state == OutboxState.sending) it.state = OutboxState.queued;
      }
      if (migrated) await _persist(prefs);
    } catch (_) {
      // Recovery is best-effort; corrupt copies stay on disk for inspection
      // instead of being deleted. The live queue simply starts empty.
    }
  }

  /// Persist atomically: tmp -> flush -> rename, previous copy kept as .bak.
  /// A force-close or dead battery during the write can no longer truncate
  /// the queue to unparseable JSON (which used to wipe every pending turn).
  Future<void> _persist(SharedPreferences prefs) async {
    final f = await _queueFile();
    await atomicWriteString(
        f, jsonEncode(items.map((e) => e.toJson()).toList()));
  }

  /// Persist a staged turn. Returns the entry.
  Future<OutboxItem> enqueue(
    SharedPreferences prefs, {
    required String id,
    required String session,
    required String text,
    required List<String> imageDataUrls,
    String webSearchMode = '',
    String webSearchQuery = '',
  }) async {
    final paths = <String>[];
    for (final u in imageDataUrls) {
      final p = await stageImage(u, id);
      if (p != null) paths.add(p);
    }
    final item = OutboxItem(
      id: id,
      session: session,
      text: text,
      images: paths,
      createdAt: DateTime.now(),
      webSearchMode: webSearchMode,
      webSearchQuery: webSearchQuery,
    );
    items.insert(0, item);
    while (items.length > kOutboxMax) {
      await _drop(items.removeLast());
    }
    await _persist(prefs);
    onChanged?.call();
    return item;
  }

  Future<void> _drop(OutboxItem it) async {
    for (final p in it.images) {
      try {
        final f = File(p);
        if (await f.exists()) await f.delete();
      } catch (_) {}
    }
  }

  /// Remove an entry the server has confirmed.
  Future<void> confirm(SharedPreferences prefs, String id) async {
    final idx = items.indexWhere((e) => e.id == id);
    if (idx < 0) return;
    await _drop(items.removeAt(idx));
    await _persist(prefs);
    onChanged?.call();
  }

  /// Put a permanently failed entry back in line for another full run.
  Future<void> retry(SharedPreferences prefs, String id) async {
    final it = items.where((e) => e.id == id).firstOrNull;
    if (it == null) return;
    it.state = OutboxState.queued;
    it.attempts = 0;
    it.nextAttemptAt = 0;
    it.lastError = null;
    it.createdAt = DateTime.now();
    await _persist(prefs);
    onChanged?.call();
    unawaited(flush(prefs));
  }

  OutboxItem? byId(String id) {
    for (final e in items) {
      if (e.id == id) return e;
    }
    return null;
  }

  bool get hasWork => items.any((e) => e.state != OutboxState.failed);

  /// Entries of one character that still need sending (failed excluded).
  List<OutboxItem> itemsFor(String session) =>
      items.where((e) => e.session == session).toList();

  bool hasWorkFor(String session) =>
      items.any((e) => e.session == session && e.state != OutboxState.failed);

  /// True while any entry is mid-flight (used to avoid overlapping flushes).
  bool get isSending => items.any((e) => e.state == OutboxState.sending);

  /// Try every entry that is due. Runs one entry at a time: a turn must not
  /// overtake an earlier one, or the chat order in the server JSONL is wrong.
  Future<void> flush(SharedPreferences prefs) async {
    final fn = sender;
    if (fn == null || !hasWork) return;
    for (final it in List<OutboxItem>.from(items)) {
      if (it.state == OutboxState.failed) continue;
      if (it.state == OutboxState.sending) continue;
      if (it.dueInSeconds > 0) continue;
      it.state = OutboxState.sending;
      onChanged?.call();
      try {
        await fn(it);
        await confirm(prefs, it.id);
        onSettled?.call(it, null, null);
      } catch (e) {
        it.attempts++;
        final f = classifySendError(e, status: _statusOf(e), body: _bodyOf(e));
        it.lastError = f.message;
        // A rejected request (bad/renamed model, bad image, upstream refusal)
        // and an auth failure will never succeed by retrying: surface them at
        // once (red bubble + snackbar) instead of leaving the user staring at
        // "努力回复中" for the full give-up window.
        final terminal =
            f.kind == SendKind.rejected || f.kind == SendKind.auth;
        if (terminal || it.exhausted) {
          it.state = OutboxState.failed;
        } else {
          if (it.attempts >= kOutboxBackoff.length) {
            it.nextAttemptAt =
                DateTime.now().millisecondsSinceEpoch + 5 * 60 * 1000;
          } else {
            it.nextAttemptAt = DateTime.now().millisecondsSinceEpoch +
                kOutboxBackoff[it.attempts - 1] * 1000;
          }
          it.state = OutboxState.queued;
        }
        await _persist(prefs);
        onChanged?.call();
        onSettled?.call(it, e, _statusOf(e));
        // A transport-level failure will hit every remaining entry too; stop
        // and let the backoff ladder space them out. Terminal failures stop the
        // loop as well: the reason is shown, not retried forever.
        if (terminal || f.isRetryable) break;
      }
    }
  }

  static int? _statusOf(Object e) => e is OutboxHttpError ? e.status : null;

  static String? _bodyOf(Object e) => e is OutboxHttpError ? e.body : null;

  /// Drop everything (used when switching characters).
  Future<void> clear(SharedPreferences prefs) async {
    for (final it in List<OutboxItem>.from(items)) {
      await _drop(it);
    }
    items.clear();
    await _persist(prefs);
    onChanged?.call();
  }
}

extension _FirstOrNull<T> on Iterable<T> {
  T? get firstOrNull => isEmpty ? null : first;
}
