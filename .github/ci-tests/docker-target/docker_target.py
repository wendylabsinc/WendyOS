"""Real Docker-target observations. Wendy execution stays in the Swift scenario."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tarfile
import io

# Reuse the reviewed private-daemon commands, config, pinned base and HTTP probe.
sys.path.insert(0, str(Path(__file__).resolve().parent.parent/'stagefile-llb'))
import fixture as shared

STATE = Path('docker-target-state.json')
LABEL = 'sh.wendy.e2e.docker-owner'
require = shared.require
docker = shared.docker
inspect = shared.inspect


def save(state):
    if os.path.lexists(STATE):
        private_state()
        flags = os.O_WRONLY | os.O_TRUNC | os.O_NOFOLLOW
    else:
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
    with os.fdopen(os.open(STATE, flags, 0o600), 'w') as f:
        json.dump(state, f, indent=2)


def private_state():
    info = STATE.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and info.st_uid == os.geteuid(),
            'unsafe Docker-target state path')


def load(app):
    private_state()  # Validate before interpreting resource names or file contents.
    state = json.loads(STATE.read_text())
    require(state['id'] == app and re.fullmatch(r'e2e-docker-[a-f0-9-]{36}', app), 'wrong fixture identity')
    root = Path(state['root'])
    require(root == Path.cwd()/app and root.is_dir() and not root.is_symlink(), 'unsafe fixture root')
    return state


def source(app, revision):
    return ('import sys\n'
            f'print({app + ":stdout:" + revision + ":one"!r}, flush=True)\n'
            f'print({app + ":stderr:" + revision!r}, file=sys.stderr, flush=True)\n'
            f'print({app + ":stdout:" + revision + ":two"!r}, flush=True)\n').encode()


def expected_output(app, revision):
    return (f'{app}:stdout:{revision}:one\n{app}:stdout:{revision}:two\n',
            f'{app}:stderr:{revision}\n')


def output_contract(stdout, stderr, app, revision, cli=False):
    expected = expected_output(app, revision)
    if cli:
        # Progress is intentionally independent of application output. Reject all
        # unexpected app-prefixed lines, duplicates and reversed stream routing.
        stdout = ''.join(line for line in stdout.splitlines(keepends=True) if line.startswith(app+':'))
        stderr = ''.join(line for line in stderr.splitlines(keepends=True) if line.startswith(app+':'))
    require((stdout, stderr) == expected, 'wrong application stdout/stderr or stream routing')


def read_cli_streams(root, revision):
    # Path.read_text() translates CRLF/lone CR. Decode bytes without that step.
    return tuple((root/(revision+'.'+stream)).read_bytes().decode('utf-8')
                 for stream in ('stdout','stderr'))


def capture_streams(argv, environment):
    # Keep subprocess bytes until explicit strict decoding; text=True translates
    # newlines before an exact-output oracle can inspect them.
    result = subprocess.run(argv,env=environment,stdin=subprocess.DEVNULL,
                            capture_output=True,timeout=15)
    stdout, stderr = result.stdout.decode('utf-8'), result.stderr.decode('utf-8')
    require(result.returncode == 0, 'cannot read process output: '+stderr)
    return stdout, stderr


def image_contract(image, state, base):
    require(image['Os'] == 'linux' and image['Architecture'] == 'arm64', 'wrong image platform')
    require(image['Config']['Entrypoint'] == ['python3','-u','main.py'] and
            image['Config'].get('Cmd') in (None, []), 'wrong finite application command')
    require(image['Config']['WorkingDir'] == '/app' and
            image['Config']['Labels'].get(LABEL) == state['id'], 'wrong image ownership/context')
    layers = base['RootFS']['Layers']
    require(layers and image['RootFS']['Layers'][:len(layers)] == layers, 'wrong pinned base layers')


def owner(container, app, name):
    require(container['Name'] == '/'+name and container['Config']['Labels'].get(LABEL) == app,
            'refusing foreign Docker-target container')
    if name == app:
        require(container['Config']['Labels'].get('wendy.managed') == 'true', 'not Wendy-managed')


def container_contract(container, state, image):
    owner(container, state['id'], state['id'])
    require(container['Image'] == image['Id'] and container['Config']['Image'] == state['id']+':latest',
            'container does not run the built image')
    require(container['Path'] == 'python3' and container['Args'] == ['-u','main.py'], 'wrong runtime command')
    status = container['State']
    require(status['Status'] == 'exited' and not status['Running'] and status['ExitCode'] == 0 and
            not status['OOMKilled'] and not status['Error'] and status['FinishedAt'] and
            container['RestartCount'] == 0, 'finite application did not finish cleanly')


def replacement_contract(container, image, state, existing):
    require(container['Id'] != state['firstContainer'] and image['Id'] != state['firstImage'],
            'rerun reused the old container or image')
    require(state['firstContainer'] not in existing, 'previous Wendy-managed container still exists')


def sentinel_contract(actual, expected):
    require(actual == expected, 'unrelated sentinel identity or process changed')


def owned_file(path):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid() and info.st_nlink == 1,
            'unsafe project file: '+path.name)
    return info


def project_directory(state):
    root = Path(state['root'])
    info = root.lstat()
    require(stat.S_ISDIR(info.st_mode) and info.st_uid == os.geteuid() and root.resolve() == root,
            'unsafe fixture directory')
    project = root/'project'
    info = project.lstat()
    require(stat.S_ISDIR(info.st_mode) and info.st_uid == os.geteuid() and
            project.resolve() == root/'project', 'unsafe project directory')
    return project


def inputs(state):
    project = project_directory(state)
    result = {}
    for name in ('Dockerfile', 'wendy.json', 'unrelated.txt'):
        path = project/name
        info = owned_file(path)
        result[name] = {'sha256':hashlib.sha256(path.read_bytes()).hexdigest(),
                        'mode':stat.S_IMODE(info.st_mode)}
    return result


def sentinel(state):
    name = state['id']+'-sentinel'
    value = inspect(state,'container',name)
    owner(value, state['id'], name)
    require(value['State']['Running'], 'sentinel stopped')
    require(shared.http(state,name) == {'sentinel':state['id']}, 'sentinel response changed')
    return {key:value[key] for key in ('Id','Image','State')}


def prepare(app):
    require(re.fullmatch(r'e2e-docker-[a-f0-9-]{36}', app), 'invalid fixture name')
    require(Path.cwd().resolve() == Path(os.environ['HOME']).resolve()/'work', 'requires per-test HOME/work')
    require(not os.path.lexists(STATE) and not os.path.lexists(app), 'pre-existing fixture state')
    for name in ('WENDY_AGENT_SOCKET','DOCKER_HOST','DOCKER_CONTEXT','DOCKER_CONFIG','BUILDX_CONFIG',
                 'BUILDX_BUILDER','BUILDKIT_HOST','WENDY_BUILDX_BUILDER','WENDY_STAGEFILE_BACKEND'):
        require(not os.environ.get(name), 'unset ambient '+name)
    own, init = (os.readlink('/proc/'+part+'/ns/mnt') for part in ('self','1'))
    require(all(re.fullmatch(r'mnt:\[[1-9][0-9]*\]', n) for n in (own, init)) and own != init,
            'requires independent mount namespace')
    expected = os.environ['WENDY_E2E_LLB_DOCKER_ROOT']
    require(Path(expected).is_absolute(), 'private Docker root must be absolute')
    root = Path.cwd()/app
    root.mkdir(mode=0o700)
    state = {'id':app, 'root':str(root), 'armed':False, 'images':[], 'beforeTags':{}, 'beforeImages':[]}
    save(state)  # Every later partial setup is owned by the after hook.
    for name in ('config','docker-config','buildx','cache'):
        (root/name).mkdir(mode=0o700)
    require(docker(state,'info','--format','{{.DockerRootDir}}').strip() == expected, 'wrong private daemon')
    state['beforeTags'] = shared.tags(state)
    state['beforeImages'] = docker(state,'image','ls','-aq','--no-trunc').splitlines()
    require(app+':latest' not in state['beforeTags'], 'pre-existing owned tag')
    require(not {app,app+'-sentinel'}.intersection(docker(state,'ps','-a','--format','{{.Names}}').splitlines()),
            'pre-existing owned container')
    base = inspect(state,'image',shared.BASE)
    require(base['Os']=='linux' and base['Architecture']=='arm64', 'preload pinned ARM64 Python base')
    state['armed'] = True
    save(state)
    with os.fdopen(os.open(root/'config/config.json', os.O_WRONLY|os.O_CREAT|os.O_EXCL, 0o600),'w') as f:
        json.dump({'completionPromptDismissed':True,'analytics':{'enabled':False}}, f)
    project = root/'project'
    project.mkdir(mode=0o700)
    (project/'Dockerfile').write_text(f'FROM {shared.BASE}\nWORKDIR /app\nLABEL {LABEL}="{app}"\n'
                                    'COPY main.py .\nENTRYPOINT ["python3", "-u", "main.py"]\nCMD []\n')
    (project/'wendy.json').write_text(json.dumps({'appId':app,'version':'1.0.0','language':'python'})+'\n')
    (project/'unrelated.txt').write_text('user content must survive the developer loop\n')
    (project/'main.py').write_bytes(source(app,'first'))
    state['inputs'] = inputs(state)
    save(state)
    server = ('from http.server import BaseHTTPRequestHandler,HTTPServer; import json\n'
              'class H(BaseHTTPRequestHandler):\n'
              ' def do_GET(self):\n'
              '  b=json.dumps({"sentinel":'+repr(app)+'}).encode(); self.send_response(200); '
              'self.end_headers(); self.wfile.write(b)\n'
              'HTTPServer(("127.0.0.1",8080),H).serve_forever()\n')
    docker(state,'run','-d','--pull=never','--network=none','--read-only','--name',app+'-sentinel',
           '--label',LABEL+'='+app,'--entrypoint','python3',shared.BASE,'-u','-c',server)
    state['sentinel'] = sentinel(state)
    save(state)
    print(json.dumps({'id':app,'root':str(root),'base':base['Id']}))


def verify(app, revision):
    require(revision in ('first','second'), 'unknown revision')
    state = load(app)
    root = Path(state['root'])
    require(inputs(state) == state['inputs'], 'run changed unrelated project inputs')
    output_contract(*read_cli_streams(root,revision), app, revision, cli=True)
    image = inspect(state,'image',app+':latest')
    state['images'].append(image['Id'])
    save(state)  # Retain the exact image even if a later assertion fails.
    image_contract(image,state,inspect(state,'image',shared.BASE))
    container = inspect(state,'container',app)
    container_contract(container,state,image)
    # Read actual stopped-container content, not the host source tree alone.
    archive = docker(state,'cp',app+':/app/main.py','-',raw=True)
    with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
        member = tar.getmember('main.py')
        require(member.isfile(), 'application source in container is not a regular file')
        actual = tar.extractfile(member).read()
    expected = source(app,revision)
    path = project_directory(state)/'main.py'
    owned_file(path)
    require(actual == expected == path.read_bytes(), 'stale or altered container source')
    stdout, stderr = capture_streams(['docker','logs',app],shared.environment(state))
    output_contract(stdout,stderr,app,revision)
    sentinel_contract(sentinel(state),state['sentinel'])
    if revision == 'second':
        replacement_contract(container,image,state,docker(state,'ps','-aq','--no-trunc').splitlines())
    else:
        state.update(firstContainer=container['Id'],firstImage=image['Id'])
        save(state)
    print(json.dumps({'revision':revision,'container':container['Id'],'image':image['Id'],
                      'sourceSHA256':hashlib.sha256(actual).hexdigest(),'stdout':stdout,'stderr':stderr,
                      'exit':container['State']['ExitCode'],'sentinel':state['sentinel'],
                      'inputsUnchanged':state['inputs']}))


def edit(app):
    state = load(app)
    path = project_directory(state)/'main.py'
    owned_file(path)
    require(inputs(state) == state['inputs'] and path.read_bytes() == source(app,'first'), 'unexpected source state')
    path.write_bytes(source(app,'second'))


def cleanup(app):
    if not os.path.lexists(STATE):
        return
    state = load(app)
    root = Path(state['root'])
    if state['armed']:
        names = set(docker(state,'ps','-a','--format','{{.Names}}').splitlines())
        for name in (app,app+'-sentinel'):
            if name in names:
                container = inspect(state,'container',name)
                owner(container,app,name)
                if name == app+'-sentinel' and 'sentinel' in state:
                    require(container['Id'] == state['sentinel']['Id'], 'refusing replaced sentinel')
                docker(state,'rm','-f',name)
        tag = app+':latest'
        if tag in shared.tags(state):
            image = inspect(state,'image',tag)
            require(image['Config']['Labels'].get(LABEL) == app, 'refusing foreign image')
            state['images'].append(image['Id'])
            save(state)
            docker(state,'image','rm',tag)
        for image in set(state['images'])-set(state['beforeImages']):
            if image in docker(state,'image','ls','-aq','--no-trunc').splitlines():
                docker(state,'image','rm',image)
        after = shared.tags(state)
        require(all(after.get(k)==v for k,v in state['beforeTags'].items()), 'pre-existing tags changed')
        require(tag not in after and not {app,app+'-sentinel'}.intersection(
            docker(state,'ps','-a','--format','{{.Names}}').splitlines()), 'owned Docker resources remain')
        require(not (set(state['images'])-set(state['beforeImages'])).intersection(
            docker(state,'image','ls','-aq','--no-trunc').splitlines()), 'owned images remain')
    shutil.rmtree(root)
    STATE.unlink()
    print('Owned Docker-target project, containers and images removed; prior tags preserved.')


if __name__ == '__main__':
    action, app = sys.argv[1:3]
    if action == 'prepare': prepare(app)
    elif action == 'verify': verify(app,sys.argv[3])
    elif action == 'edit': edit(app)
    elif action == 'cleanup': cleanup(app)
    else: raise ValueError(action)
