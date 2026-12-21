import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:ollama_app/local_store.dart';
import 'package:ollama_app/sync_progress.dart';

void main() {
  group('SyncProgress', () {
    test('fraction uses byte estimate when known', () {
      const p = SyncProgress(
          session: 's', phase: 'download', bytes: 50, totalBytes: 200);
      expect(p.fraction, closeTo(0.25, 1e-9));
    });

    test('fraction is null (indeterminate) when size unknown', () {
      const p = SyncProgress(session: 's', bytes: 50);
      expect(p.fraction, isNull);
    });

    test('fraction clamps to 1 when the estimate was low', () {
      const p = SyncProgress(session: 's', bytes: 300, totalBytes: 200);
      expect(p.fraction, 1.0);
    });

    test('label shows count, percent, bytes and speed', () {
      const p = SyncProgress(
        session: 's',
        total: 350,
        bytes: 320 * 1024,
        totalBytes: 500 * 1024,
        speedBps: 180 * 1024,
      );
      final l = p.label();
      expect(l, contains('同步中'));
      expect(l, contains('350条'));
      expect(l, contains('64%'));
      expect(l, contains('320 KB'));
      expect(l, contains('/s'));
    });

    test('label never looks like an error while connecting', () {
      const p = SyncProgress(session: 's');
      expect(p.label(), '同步中');
    });

    test('fmtBytes formats B / KB / MB sensibly', () {
      expect(fmtBytes(512), '512 B');
      expect(fmtBytes(2 * 1024), '2.0 KB');
      expect(fmtBytes(120 * 1024), '120 KB');
      expect(fmtBytes(3 * 1024 * 1024), '3.0 MB');
    });
  });

  group('TransferMeter', () {
    test('first chunk has no speed yet, later chunks smooth an EWMA', () {
      var now = DateTime(2026, 1, 1, 0, 0, 0);
      final m = TransferMeter(smoothing: 0.5, clock: () => now);
      m.add(1000);
      expect(m.bytes, 1000);
      expect(m.speedBps, 0); // no previous timestamp

      now = now.add(const Duration(seconds: 1));
      m.add(1000); // instant 1000 B/s
      expect(m.speedBps, closeTo(1000, 1e-6));

      now = now.add(const Duration(seconds: 1));
      m.add(3000); // instant 3000 B/s, ewma = 0.5*1000 + 0.5*3000
      expect(m.speedBps, closeTo(2000, 1e-6));
      expect(m.bytes, 5000);
    });

    test('zero-byte chunks do not poison the speed', () {
      var now = DateTime(2026, 1, 1);
      final m = TransferMeter(clock: () => now);
      m.add(0);
      now = now.add(const Duration(seconds: 1));
      m.add(0);
      expect(m.speedBps, 0);
    });
  });

  group('atomic persistence', () {
    test('write keeps the previous copy as .bak and reads survive corruption',
        () async {
      final dir = await Directory.systemTemp.createTemp('tl_atomic_');
      try {
        final f = File('${dir.path}/q.json');
        await atomicWriteString(f, '[1,2,3]');
        expect(await f.readAsString(), '[1,2,3]');

        await atomicWriteString(f, '[4,5,6]');
        // Previous good copy is kept as .bak.
        expect(await File('${f.path}.bak').readAsString(), '[1,2,3]');
        expect(await f.readAsString(), '[4,5,6]');
        // No temp files left behind.
        expect(await File('${f.path}.tmp').exists(), isFalse);

        // Truncate the primary (simulating a crash-corrupted file): the
        // backup still parses and is returned.
        await f.writeAsString('[4,5');
        final raw = await readWithBackup(f, validate: isJson);
        expect(raw, '[1,2,3]');
      } finally {
        await dir.delete(recursive: true);
      }
    });

    test('missing primary falls back to the backup', () async {
      final dir = await Directory.systemTemp.createTemp('tl_atomic_');
      try {
        final f = File('${dir.path}/q.json');
        await atomicWriteString(f, '{"a":1}');
        await atomicWriteString(f, '{"a":2}');
        await f.delete();
        expect(await readWithBackup(f, validate: isJson), '{"a":1}');
      } finally {
        await dir.delete(recursive: true);
      }
    });

    test('no usable copy returns null instead of throwing', () async {
      final dir = await Directory.systemTemp.createTemp('tl_atomic_');
      try {
        final f = File('${dir.path}/q.json');
        await f.writeAsString('not json');
        expect(await readWithBackup(f, validate: isJson), isNull);
      } finally {
        await dir.delete(recursive: true);
      }
    });
  });
}
