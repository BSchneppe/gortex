"""One-shot public Darwin arm64 adapter compilation. Never indexes a corpus."""
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import tarfile
import time

ROOT = Path(__file__).resolve().parent
MANIFEST = json.loads((ROOT / 'replay/manifest.json').read_text())
START = time.monotonic()
OUT = ROOT / 'artifact'
WORK = Path(os.environ['RUNNER_TEMP']) / 'adapter-1720'


def run(command, cwd=None, timeout=1200):
    remaining = 1440 - (time.monotonic() - START)
    if remaining <= 0:
        raise TimeoutError('24-minute preparation deadline')
    result = subprocess.run(command, cwd=cwd, check=True, stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, text=True, timeout=min(timeout, remaining))
    return result.stdout.strip()


def digest(path):
    with path.open('rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


def main():
    if platform.system() != 'Darwin' or platform.machine() != 'arm64':
        raise RuntimeError('requires native Darwin arm64, no emulation')
    if os.environ.get('GOTOOLCHAIN') != 'local':
        raise RuntimeError('automatic toolchain download must be disabled')
    OUT.mkdir()
    WORK.mkdir()
    for name, expected in MANIFEST['sources'].items():
        if digest(ROOT / 'replay' / name) != expected:
            raise RuntimeError('source hash mismatch: ' + name)
    go_version = run(['go', 'version'])
    if go_version != 'go version go' + MANIFEST['go_version'] + ' darwin/arm64':
        raise RuntimeError('unexpected Go version: ' + go_version)
    if run(['go', 'env', 'GOOS', 'GOARCH', 'CGO_ENABLED']).splitlines() != ['darwin', 'arm64', '1']:
        raise RuntimeError('unexpected Go target/CGO')
    provenance = {'scope': MANIFEST['scope'], 'go': go_version,
                  'os': run(['sw_vers']), 'architecture': platform.machine(),
                  'clang': run(['clang', '--version']), 'clang_target': run(['clang', '-dumpmachine']),
                  'flags': ['-trimpath', '-buildvcs=false', '-p=2'],
                  'CGO_CFLAGS': os.environ['CGO_CFLAGS'], 'CGO_CXXFLAGS': os.environ['CGO_CXXFLAGS'],
                  'arms': {}, 'workflow_commit': os.environ.get('GITHUB_SHA')}
    configuration_hashes = None
    for arm, expected in MANIFEST['arms'].items():
        repo = WORK / arm
        run(['git', 'init', '-q', str(repo)], timeout=30)
        run(['git', '-C', str(repo), 'remote', 'add', 'origin', MANIFEST['repository']], timeout=30)
        run(['git', '-C', str(repo), '-c', 'credential.helper=', 'fetch', '--depth=1', 'origin', expected['commit']], timeout=180)
        commit = run(['git', '-C', str(repo), 'rev-parse', 'FETCH_HEAD'])
        tree = run(['git', '-C', str(repo), 'rev-parse', 'FETCH_HEAD^{tree}'])
        if commit != expected['commit'] or tree != expected['tree']:
            raise RuntimeError('public source identity mismatch')
        # Export attributes matter; compare normalized bytes against pinned git archive.
        archive = WORK / (arm + '.tar')
        with archive.open('xb') as stream:
            subprocess.run(['git', '-C', str(repo), 'archive', 'FETCH_HEAD'], stdout=stream, check=True, timeout=120)
        source = WORK / (arm + '-source')
        source.mkdir()
        count = 0
        content = hashlib.sha256()
        with tarfile.open(archive) as tar:
            for item in tar:
                if item.isfile():
                    data = tar.extractfile(item).read()
                    content.update(item.name.encode() + b'\0' + hashlib.sha256(data).digest())
                    count += 1
            if count != expected['archive_files'] or content.hexdigest() != expected['archive_content_digest']:
                raise RuntimeError('public archive content mismatch')
            tar.extractall(source, filter='data')
        if 'go ' + MANIFEST['go_version'] not in (source / 'go.mod').read_text().splitlines():
            raise RuntimeError('go.mod version mismatch')
        configs = {str(p.relative_to(source)): digest(p) for p in (source / 'internal/config').rglob('*') if p.is_file()}
        if configuration_hashes is not None and configs != configuration_hashes:
            raise RuntimeError('baseline/candidate config differs')
        configuration_hashes = configs
        for kind, name in [('timing', 'timing.go'), ('diagnostic', 'diagnostic_darwin.go')]:
            target = source / 'cmd' / ('replay1048' + kind)
            target.mkdir()
            shutil.copyfile(ROOT / 'replay' / name, target / 'main.go')
            binary = OUT / (arm + '-' + kind)
            run(['go', 'build', '-trimpath', '-buildvcs=false', '-p=2', '-o', str(binary), './cmd/replay1048' + kind], cwd=source)
            help_text = run([str(binary), '--help'], timeout=10)
            (OUT / (arm + '-' + kind + '-help.txt')).write_text(help_text + '\n')
            (OUT / (arm + '-' + kind + '-build-info.txt')).write_text(run(['go', 'version', '-m', str(binary)]) + '\n')
        checks = WORK / (arm + '-selfcheck')
        run([str(OUT / (arm + '-diagnostic')), '--diagnostic-selfcheck', str(checks)], timeout=60)
        shutil.copyfile(checks / 'selfcheck.json', OUT / (arm + '-selfcheck.json'))
        provenance['arms'][arm] = dict(expected, archive_sha256=digest(archive),
                                      verified_content_digest=content.hexdigest(), selfcheck_exit=0)
        # Hosted disposable build intermediates only, not measurement evidence.
        shutil.rmtree(repo)
        shutil.rmtree(source)
        archive.unlink()
    run(['clang', '-O2', '-g', '-fno-strict-aliasing', str(ROOT / 'replay/terminal-meter.c'), '-o', str(OUT / 'terminal-meter')], timeout=30)
    provenance['config_hashes'] = configuration_hashes
    provenance['seconds'] = time.monotonic() - START
    (OUT / 'provenance.json').write_text(json.dumps(provenance, indent=2))
    for name in ['timing.go', 'diagnostic_darwin.go', 'terminal-meter.c', 'manifest.json']:
        shutil.copyfile(ROOT / 'replay' / name, OUT / name)
    shutil.copyfile(ROOT / 'build.py', OUT / 'build.py')
    files = sorted(p for p in OUT.iterdir() if p.is_file())
    (OUT / 'SHA256SUMS').write_text(''.join(digest(p) + '  ' + p.name + '\n' for p in files))
    print('COMPILE_AND_TINY_SELFCHECKS_COMPLETE; no corpus or benchmark run')


if __name__ == '__main__':
    try:
        main()
    except subprocess.CalledProcessError as error:
        print((error.stderr or '')[-16000:])
        raise
