/// Crash-safe local persistence helpers.
///
/// A sync or a queue update interrupted by a force-close or a dead battery
/// could previously leave a half-written JSON string behind (and a failed
/// parse silently wiped the pending queue). Everything here is written to a
/// `.tmp` sibling, flushed, then renamed into place; the previous good copy
/// is kept as `.bak` and tried when the primary is missing or corrupt.
library;

import 'dart:convert';
import 'dart:io';

/// Atomically replace [target] with [data] (tmp + flush + rename, old copy
/// kept as `.bak`). A crash at any point leaves either the old or the new
/// complete file readable, never a truncated one.
Future<void> atomicWriteString(File target, String data) async {
  await target.parent.create(recursive: true);
  final tmp = File('${target.path}.tmp');
  final raf = await tmp.open(mode: FileMode.writeOnly);
  try {
    await raf.writeString(data);
    await raf.flush();
  } finally {
    await raf.close();
  }
  final bak = File('${target.path}.bak');
  if (await target.exists()) {
    if (await bak.exists()) await bak.delete();
    await target.rename(bak.path);
  }
  await tmp.rename(target.path);
}

/// True when [s] parses as JSON.
bool isJson(String s) {
  try {
    jsonDecode(s);
    return true;
  } catch (_) {
    return false;
  }
}

/// Read [target], falling back to `<target>.bak` when the primary is missing
/// or fails [validate]. Returns null when neither holds usable data.
Future<String?> readWithBackup(File target, {bool Function(String)? validate}) async {
  for (final f in [target, File('${target.path}.bak')]) {
    try {
      if (!await f.exists()) continue;
      final s = await f.readAsString();
      if (validate == null || validate(s)) return s;
    } catch (_) {
      // try the backup
    }
  }
  return null;
}
