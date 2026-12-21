/// Live progress model for a history sync: bytes received, estimated total
/// size, message count and a smoothed transfer speed.
///
/// Kept pure (no Flutter imports) so the speed math and formatting are
/// unit-testable on their own. The UI reads [SyncProgress] to paint the thin
/// bar under the app bar and the status line in the header, instead of
/// flashing unrelated "offline/error" messages while a big history streams in.
library;

class SyncProgress {
  const SyncProgress({
    required this.session,
    this.phase = 'connecting',
    this.loaded = 0,
    this.total,
    this.bytes = 0,
    this.totalBytes,
    this.speedBps = 0,
  });

  /// Character this sync belongs to.
  final String session;

  /// 'connecting' | 'download' | 'apply'
  final String phase;

  /// Messages received so far (known at apply time).
  final int loaded;

  /// Messages on the server, when known from the probe / response header.
  final int? total;

  /// Payload bytes received so far.
  final int bytes;

  /// Estimated payload size (X-History-Bytes header), null when unknown.
  final int? totalBytes;

  /// Smoothed transfer speed in bytes/second.
  final double speedBps;

  /// 0..1 when the total size is known, otherwise null (indeterminate bar).
  double? get fraction {
    if (totalBytes != null && totalBytes! > 0) {
      return (bytes / totalBytes!).clamp(0.0, 1.0);
    }
    return null;
  }

  SyncProgress copyWith({
    String? phase,
    int? loaded,
    int? total,
    int? bytes,
    int? totalBytes,
    double? speedBps,
  }) {
    return SyncProgress(
      session: session,
      phase: phase ?? this.phase,
      loaded: loaded ?? this.loaded,
      total: total ?? this.total,
      bytes: bytes ?? this.bytes,
      totalBytes: totalBytes ?? this.totalBytes,
      speedBps: speedBps ?? this.speedBps,
    );
  }

  /// One-line status for the header:
  ///   "同步中 · 350条 · 64% · 320 KB · 180 KB/s"
  /// Never pretends to be an error: transient slowness just shows a rate.
  String label() {
    final parts = <String>['同步中'];
    if (total != null && total! > 0) parts.add('${total!}条');
    final f = fraction;
    if (f != null) parts.add('${(f * 100).round()}%');
    if (bytes > 0) parts.add(fmtBytes(bytes));
    if (speedBps > 0) parts.add('${fmtBytes(speedBps.round())}/s');
    return parts.join(' · ');
  }
}

/// Human-readable byte count: "512 B", "12 KB", "1.4 MB".
String fmtBytes(int n) {
  if (n < 1024) return '$n B';
  if (n < 1024 * 1024) return '${(n / 1024).toStringAsFixed(n < 10 * 1024 ? 1 : 0)} KB';
  return '${(n / (1024 * 1024)).toStringAsFixed(1)} MB';
}

/// Smoothed transfer speed. Feed each received chunk with its byte count; an
/// EWMA keeps the displayed speed from jittering with every packet. The clock
/// is injectable so tests are deterministic.
class TransferMeter {
  TransferMeter({this.smoothing = 0.25, DateTime Function()? clock})
      : _clock = clock ?? DateTime.now;

  final double smoothing;
  final DateTime Function() _clock;

  int _bytes = 0;
  double _speed = 0;
  DateTime? _last;

  int get bytes => _bytes;
  double get speedBps => _speed;

  void add(int n) {
    _bytes += n;
    final now = _clock();
    final last = _last;
    _last = now;
    if (last == null || n <= 0) return;
    final dt = now.difference(last).inMicroseconds / 1e6;
    if (dt <= 0) return;
    final instant = n / dt;
    _speed = _speed <= 0 ? instant : _speed * (1 - smoothing) + instant * smoothing;
  }
}
