"""Owned Docker observations for the real direct-LLB build journey; no fake CLI."""
import hashlib
import json
import os
import pathlib
import re
import shutil
import stat
import subprocess
import sys
import time

STATE = pathlib.Path('llb-state.json')
BASE = 'python:3.11-slim@sha256:94c50be2dc994b873b55bc123e95e6dbade08095b3dfd790f51c34de3f08cbb7'
BUILDKIT = 'moby/buildkit@sha256:baf6138eb8c37644800c7c913fba051e840ebb9ba13eaf92d92ef9a1712d0b4c'
LABEL = 'sh.wendy.e2e.llb-owner'
MARKER = 'worker reaches this service at http://api:8080 (via /etc/hosts)'


def require(value, message):
    if not value:
        raise RuntimeError(message)


def save(state):
    STATE.write_text(json.dumps(state, indent=2) + '\n')


def environment(state):
    env = dict(os.environ)
    root = pathlib.Path(state['root'])
    env.update(DOCKER_CONFIG=str(root/'docker-config'), BUILDX_CONFIG=str(root/'buildx'),
               WENDY_CONFIG_DIR=str(root/'config'), XDG_CACHE_HOME=str(root/'cache'),
               WENDY_BUILDX_BUILDER=state['id'],
               WENDY_RUN_NO_CLOUD_FALLBACK='1', WENDY_ANALYTICS='false',
               WENDY_NO_UPDATE_CHECK='1', WENDY_SECRET_STORE='file', CI='1', NO_COLOR='1')
    return env


def docker(state, *args, timeout=30, raw=False):
    result = subprocess.run(['docker', *args], env=environment(state), stdin=subprocess.DEVNULL,
                            capture_output=True, text=not raw, timeout=timeout)
    require(result.returncode == 0, 'docker ' + ' '.join(args) + ': ' + str(result.stderr))
    return result.stdout


def inspect(state, kind, ref):
    return json.loads(docker(state, kind, 'inspect', ref))[0]


def tags(state):
    rows = docker(state, 'image', 'ls', '--no-trunc', '--format', '{{.Repository}}:{{.Tag}} {{.ID}}')
    return dict(row.split() for row in rows.splitlines() if not row.startswith('<none>:<none> '))


def image_contract(image, source, expected, base):
    require(image['Os'] == 'linux' and image['Architecture'] == 'arm64', 'wrong image platform')
    require(image['Config']['User'] == '65532', 'Stagefile image must retain its non-root default user')
    require(image['Config']['Entrypoint'] == ['python3', 'main.py'], 'wrong image entrypoint')
    require(image['Config'].get('Cmd') in (None, []), 'base command was not cleared')
    layers = base['RootFS']['Layers']
    require(layers and image['RootFS']['Layers'][:len(layers)] == layers, 'image did not retain locked base layers')
    require(source == expected, 'image source differs from project source')


def payload_contract(payload, app, note):
    require(payload['service'] == 'api' and payload['wendy_app_id'] == app, 'wrong API identity')
    require(payload['note'] == note, 'stale or wrong HTTP payload')
    require(payload['hostname'] == app and payload['ip'] == '127.0.0.1', 'wrong isolated API host')
    require(payload['wendy_hostname'] == app, 'wrong Wendy hostname')


def owned(container, state, name):
    require(container['Name'] == '/'+name and container['Config']['Labels'].get(LABEL) == state['id'],
            'refusing to remove a container without matching ownership')


def project_setup(project, example, app):
    project.mkdir()
    for name in ('build.stagefile.yaml', 'build.stagefile.lock.yaml', 'main.py'):
        shutil.copyfile(example/name, project/name)
    # The enclosing workspace stays private; this file is baked into a non-root image.
    (project/'main.py').chmod(0o644)
    require((project/'main.py').read_text().count(MARKER) == 1, 'example response marker changed')
    digest = re.findall(r'^\s+python:3\.11-slim: (sha256:[a-f0-9]{64})$',
                        (project/'build.stagefile.lock.yaml').read_text(), re.M)
    require(digest == [BASE.split('@')[1]], 'preloaded base differs from the committed lock')
    (project/'wendy.json').write_text(json.dumps({'appId':app, 'version':'1.0.0', 'platform':'linux/arm64',
        'language':'python', 'entitlements':[{'type':'network'}]})+'\n')
    return {name:hashlib.sha256((project/name).read_bytes()).hexdigest()
            for name in ('build.stagefile.yaml', 'build.stagefile.lock.yaml', 'wendy.json')}


def unchanged(state):
    project = pathlib.Path(state['root'])/'project'
    require(stat.S_IMODE((project/'main.py').stat().st_mode) == 0o644,
            'public application source must remain mode 0644 for the non-root image')
    for name, digest in state['inputs'].items():
        require(hashlib.sha256((project/name).read_bytes()).hexdigest() == digest, 'build changed '+name)


def prepare(app, example):
    home = pathlib.Path(os.environ['HOME']).resolve()
    require(pathlib.Path.cwd().resolve() == home/'work', 'requires per-test HOME/work')
    require(re.fullmatch(r'e2e-llb-[a-f0-9-]+', app), 'invalid owned app name')
    require(not os.path.lexists(STATE), 'stale LLB fixture state')
    for name in ('WENDY_AGENT_SOCKET','DOCKER_HOST','DOCKER_CONTEXT','DOCKER_CONFIG','BUILDX_CONFIG',
                 'BUILDX_BUILDER','BUILDKIT_HOST','WENDY_BUILDX_BUILDER','WENDY_STAGEFILE_BACKEND'):
        require(not os.environ.get(name), 'unset ambient '+name)
    root = home/'work'/app
    state = {'id':app, 'root':str(root), 'images':[], 'containers':{}, 'inputs':{},
             'armed':False, 'beforeTags':{}, 'beforeImages':[]}
    # Check the independent mount namespace before contacting the standard socket.
    own_ns = os.readlink('/proc/self/ns/mnt')
    init_ns = os.readlink('/proc/1/ns/mnt')
    require(re.fullmatch(r'mnt:\[[1-9][0-9]*\]', own_ns) and
            re.fullmatch(r'mnt:\[[1-9][0-9]*\]', init_ns) and own_ns != init_ns,
            'requires a private mount namespace')
    expected = os.environ['WENDY_E2E_LLB_DOCKER_ROOT']
    require(pathlib.Path(expected).is_absolute(), 'private Docker root must be absolute')
    require(not root.exists(), 'owned project already exists')
    root.mkdir(mode=0o700)
    save(state)
    for name in ('config','docker-config','buildx','cache'):
        (root/name).mkdir(mode=0o700)
    actual = docker(state, 'info', '--format', '{{.DockerRootDir}}').strip()
    require(pathlib.Path(expected).is_absolute() and actual == expected, 'wrong private Docker root')
    state['beforeTags'] = tags(state)
    state['beforeImages'] = docker(state, 'image', 'ls', '-aq', '--no-trunc').splitlines()
    require(app+':latest' not in state['beforeTags'], 'owned image tag already exists')
    names = set(docker(state, 'ps', '-a', '--format', '{{.Names}}').splitlines())
    require(not names.intersection({app+'-'+x for x in ('first','second','sentinel','probe')}
                                  | {'buildx_buildkit_'+app+'-oci0'}), 'owned container already exists')
    require(app+'-oci' not in docker(state,'buildx','ls','--format','{{.Name}}').splitlines(),
            'owned builder already exists')
    for ref in (BASE, BUILDKIT):
        require(inspect(state, 'image', ref)['Architecture'] == 'arm64', 'preload pinned ARM64 '+ref)
    require('buildx_buildkit_'+app+'-oci0_state' not in docker(state,'volume','ls','-q').splitlines(),
            'owned builder volume already exists')
    state['armed'] = True
    save(state)  # after hook can now remove every partial setup resource
    with os.fdopen(os.open(root/'config/config.json', os.O_WRONLY|os.O_CREAT|os.O_EXCL, 0o600),'w') as f:
        json.dump({'completionPromptDismissed':True,'analytics':{'enabled':False}},f)
    state['inputs'] = project_setup(root/'project', pathlib.Path(example), app)
    save(state)
    docker(state,'buildx','create','--name',app+'-oci','--driver','docker-container',
           '--driver-opt','network=host','--driver-opt','image='+BUILDKIT)
    # Sentinel has its own identity and real HTTP server, before the Wendy build.
    server = ('from http.server import BaseHTTPRequestHandler,HTTPServer; import json\n'
              'class H(BaseHTTPRequestHandler):\n'
              ' def do_GET(self):\n'
              '  b=json.dumps({"sentinel":'+repr(app)+'}).encode(); self.send_response(200); '
              'self.end_headers(); self.wfile.write(b)\n'
              'HTTPServer(("127.0.0.1",8080),H).serve_forever()\n')
    start(state, 'sentinel', BASE, ['--entrypoint','python3'], ['-u','-c',server])
    state['sentinel'] = sentinel(state)
    save(state)
    print(json.dumps({'root':str(root),'id':app}))


def start(state, suffix, image, options=(), arguments=()):
    name = state['id']+'-'+suffix
    cid = docker(state, 'run','-d','--pull=never','--network=none','--read-only',
                 '--name',name,'--label',LABEL+'='+state['id'], '--hostname',state['id'],
                 '--add-host',state['id']+':127.0.0.1','--env','WENDY_APP_ID='+state['id'],
                 '--env','WENDY_HOSTNAME='+state['id'], *options, image, *arguments)
    cid = cid.strip()
    state['containers'][name] = cid
    save(state)
    return name


def http(state, name):
    deadline = time.monotonic()+15
    while True:
        result = subprocess.run(['docker','exec',name,'python3','-c',
            "import urllib.request; print(urllib.request.urlopen('http://127.0.0.1:8080',timeout=2).read().decode())"],
            env=environment(state),capture_output=True,text=True,timeout=5)
        if result.returncode == 0:
            return json.loads(result.stdout)
        if time.monotonic() >= deadline:
            raise RuntimeError('HTTP server did not become ready: '+result.stderr)
        time.sleep(0.1)


def sentinel(state):
    name = state['id']+'-sentinel'
    value = inspect(state,'container',name)
    owned(value,state,name)
    require(value['State']['Running'], 'sentinel stopped')
    require(http(state,name) == {'sentinel':state['id']}, 'wrong sentinel HTTP response')
    return {key:value[key] for key in ('Id','Image','State')}


def verify(suffix):
    state = json.loads(STATE.read_text())
    unchanged(state)
    project = pathlib.Path(state['root'])/'project'
    tag = state['id']+':latest'
    image = inspect(state,'image',tag)
    state['images'].append(image['Id']); save(state)
    source = docker(state,'run','--rm','--pull=never','--network=none','--name',state['id']+'-probe',
                    '--label',LABEL+'='+state['id'],'--entrypoint','/bin/cat',tag,'main.py',raw=True)
    expected = (project/'main.py').read_bytes()
    base = inspect(state,'image',BASE)
    image_contract(image,source,expected,base)
    name = start(state,suffix,tag)
    payload = http(state,name)
    note = MARKER if suffix == 'first' else state['id']+' revised payload'
    payload_contract(payload,state['id'],note)
    require(sentinel(state) == state['sentinel'], 'sentinel process or state changed')
    if suffix == 'first':
        state['firstImage'] = image['Id']; save(state)
    else:
        require(image['Id'] != state['firstImage'], 'rebuild reused stale image')
        payload_contract(http(state,state['id']+'-first'),state['id'],MARKER)
    print(json.dumps({'phase':suffix,'image':image['Id'],'platform':image['Os']+'/'+image['Architecture'],
                      'user':image['Config']['User'],'entrypoint':image['Config']['Entrypoint'],'cmd':image['Config'].get('Cmd'),
                      'projectSourceMode':oct(stat.S_IMODE((project/'main.py').stat().st_mode)),
                      'sourceSHA256':hashlib.sha256(source).hexdigest(),'baseImage':base['Id'],
                      'lockedBaseLayers':base['RootFS']['Layers'],'imageLayers':image['RootFS']['Layers'],'payload':payload,
                      'sentinel':state['sentinel'],'inputsUnchanged':state['inputs']}))


def edit():
    state = json.loads(STATE.read_text()); unchanged(state)
    path = pathlib.Path(state['root'])/'project/main.py'
    text = path.read_text(); require(text.count(MARKER)==1,'source edit anchor changed')
    path.write_text(text.replace(MARKER,state['id']+' revised payload'))
    unchanged(state)


def cleanup(app):
    if not os.path.lexists(STATE):
        return
    require(STATE.is_file() and not STATE.is_symlink() and STATE.stat().st_nlink == 1, 'unsafe LLB state path')
    state = json.loads(STATE.read_text()); failures=[]
    require(state['id'] == app, 'refusing cleanup of another fixture identity')
    root=pathlib.Path(state['root'])
    require(root.parent==pathlib.Path.cwd() and root.name==state['id'], 'unsafe project cleanup path')
    if not state['armed']:
        shutil.rmtree(root); STATE.unlink()
        return
    def attempt(fn):
        try: fn()
        except Exception as error: failures.append(str(error))
    existing = set(docker(state,'ps','-a','--format','{{.Names}}').splitlines())
    for suffix in ('first','second','sentinel','probe'):
        name = state['id']+'-'+suffix
        if name in existing:
            def remove(name=name):
                value=inspect(state,'container',name); owned(value,state,name)
                if name in state['containers']:
                    require(value['Id']==state['containers'][name], 'owned container identity changed')
                docker(state,'rm','-f',name)
            attempt(remove)
    builder=state['id']+'-oci'
    if builder in docker(state,'buildx','ls','--format','{{.Name}}').splitlines():
        attempt(lambda: docker(state,'buildx','rm',builder))
    # Buildx owns precisely this node/volume, even if bootstrap failed midway.
    node='buildx_buildkit_'+builder+'0'
    if node in docker(state,'ps','-a','--format','{{.Names}}').splitlines():
        attempt(lambda: docker(state,'rm','-f',node))
    if node+'_state' in docker(state,'volume','ls','-q').splitlines():
        attempt(lambda: docker(state,'volume','rm',node+'_state'))
    current=tags(state); tag=state['id']+':latest'
    if tag in current:
        state['images'].append(current[tag]); attempt(lambda: docker(state,'image','rm',tag))
    for image in set(state['images'])-set(state['beforeImages']):
        if image in docker(state,'image','ls','-aq','--no-trunc').splitlines():
            attempt(lambda image=image: docker(state,'image','rm',image))
    after=tags(state)
    require(all(after.get(tag)==value for tag,value in state['beforeTags'].items()),
            'pre-existing image tags changed')
    remaining=set(docker(state,'ps','-a','--format','{{.Names}}').splitlines())
    require(not remaining.intersection({state['id']+'-'+x for x in ('first','second','sentinel','probe')} | {node}),
            'owned containers remain after cleanup')
    require(builder not in docker(state,'buildx','ls','--format','{{.Name}}').splitlines(), 'owned builder remains')
    require(node+'_state' not in docker(state,'volume','ls','-q').splitlines(), 'owned builder volume remains')
    require(tag not in after, 'owned image tag remains')
    remaining_images=set(docker(state,'image','ls','-aq','--no-trunc').splitlines())
    require(not remaining_images.intersection(set(state['images'])-set(state['beforeImages'])),
            'owned image IDs remain')
    require(not failures, '; '.join(failures))
    root=pathlib.Path(state['root'])
    require(root.parent==pathlib.Path.cwd() and root.name==state['id'], 'unsafe project cleanup path')
    shutil.rmtree(root); STATE.unlink()
    print('Owned LLB project, containers, tags, builder and volume removed; prior tags preserved.')


if __name__ == '__main__':
    command=sys.argv[1]
    if command=='prepare': prepare(sys.argv[2],sys.argv[3])
    elif command=='verify': verify(sys.argv[2])
    elif command=='edit': edit()
    elif command=='cleanup': cleanup(sys.argv[2])
    else: raise ValueError(command)
