"""Offline oracle/filesystem controls. No fake Wendy or Docker executables."""
import copy
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import docker_target as fixture

APP = 'e2e-docker-11111111-1111-1111-1111-111111111111'


class DockerTargetControls(unittest.TestCase):
    def test_real_finite_source_stdout_stderr_and_revision_change(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory)/'main.py'
            for phase in ('first','second'):
                path.write_bytes(fixture.source(APP,phase))
                result = subprocess.run([sys.executable,str(path)],capture_output=True,text=True,timeout=3)
                self.assertEqual(result.returncode,0)
                self.assertEqual(result.stdout,APP+':stdout:'+phase+':one\n'+APP+':stdout:'+phase+':two\n')
                self.assertEqual(result.stderr,APP+':stderr:'+phase+'\n')
                fixture.output_contract(result.stdout,result.stderr,APP,phase)
                fixture.output_contract('Building image...\n'+result.stdout,
                                        result.stderr+'Application stopped.\n',APP,phase,cli=True)

    def test_exact_output_oracle_rejects_wrong_identity_revision_routing_duplicates_and_omissions(self):
        stdout,stderr=fixture.expected_output(APP,'first')
        for out,err in [(stdout.replace('first','second'),stderr),
                        (stdout.replace(APP,'foreign'),stderr),(stderr,stdout),
                        (stdout+stdout,stderr),(stdout,stderr+stderr),
                        (stdout.splitlines(keepends=True)[0],stderr),
                        (stdout.rstrip('\n'),stderr),(stdout,stderr.rstrip('\n')),
                        (stdout.replace('\n','\r\n'),stderr)]:
            for cli in (False,True):
                with self.subTest(cli=cli),self.assertRaises(RuntimeError):
                    fixture.output_contract(out,err,APP,'first',cli=cli)
        with self.assertRaises(RuntimeError):
            fixture.output_contract(stdout+'unexpected\n',stderr,APP,'first')

    def test_image_oracle_rejects_wrong_platform_command_base_context_and_label(self):
        good = {'Id':'new-image','Os':'linux','Architecture':'arm64',
                'Config':{'Entrypoint':['python3','-u','main.py'],'Cmd':[],
                          'WorkingDir':'/app','Labels':{fixture.LABEL:APP}},
                'RootFS':{'Layers':['base','app']}}
        base = {'RootFS':{'Layers':['base']}}
        fixture.image_contract(good,{'id':APP},base)
        paths = [(('Os',),'darwin'),(('Architecture',),'amd64'),
                 (('Config','Entrypoint'),['false']), (('Config','Cmd'),['wrong']),
                 (('Config','WorkingDir'),'/wrong'),(('Config','Labels'),{}),
                 (('RootFS','Layers'),['wrong-base','app'])]
        for path, value in paths:
            bad=copy.deepcopy(good); target=bad
            for key in path[:-1]: target=target[key]
            target[path[-1]]=value
            with self.subTest(path=path), self.assertRaises(RuntimeError):
                fixture.image_contract(bad,{'id':APP},base)

    def test_container_oracle_rejects_wrong_owner_image_command_and_unclean_exit(self):
        good={'Id':'new-container','Name':'/'+APP,'Image':'new-image',
              'Config':{'Image':APP+':latest','Labels':{fixture.LABEL:APP,'wendy.managed':'true'}},
              'Path':'python3','Args':['-u','main.py'],'RestartCount':0,
              'State':{'Status':'exited','Running':False,'ExitCode':0,'OOMKilled':False,
                       'Error':'','FinishedAt':'2026-11-30T13:00:00Z'}}
        fixture.container_contract(good,{'id':APP},{'Id':'new-image'})
        paths=[(('Name',),'/foreign'),(('Image',),'old-image'),(('Config','Image'),'foreign:latest'),
               (('Config','Labels'),{fixture.LABEL:APP}), (('Path',),'sh'),(('Args',),['wrong']),
               (('State','Running'),True),(('State','ExitCode'),9),(('State','OOMKilled'),True),
               (('State','Status'),'running'),(('State','FinishedAt'),''),(('State','Error'),'start failed'),
               (('RestartCount',),1)]
        for path,value in paths:
            bad=copy.deepcopy(good);target=bad
            for key in path[:-1]: target=target[key]
            target[path[-1]]=value
            with self.subTest(path=path),self.assertRaises(RuntimeError):
                fixture.container_contract(bad,{'id':APP},{'Id':'new-image'})


    def test_replacement_and_sentinel_oracles_reject_stale_or_unrelated_changes(self):
        state={'firstContainer':'old-container','firstImage':'old-image'}
        fixture.replacement_contract({'Id':'new-container'},{'Id':'new-image'},state,['new-container'])
        for container,image,existing in [('old-container','new-image',[]),
                                          ('new-container','old-image',[]),
                                          ('new-container','new-image',['old-container'])]:
            with self.assertRaises(RuntimeError):
                fixture.replacement_contract({'Id':container},{'Id':image},state,existing)
        original={'Id':'sentinel','Image':'base','State':{'Running':True,'Pid':123,'StartedAt':'initial'}}
        fixture.sentinel_contract(original,copy.deepcopy(original))
        for bad in [{**original,'Id':'replacement'}, {**original,'Image':'different'},
                    {**original,'State':{**original['State'],'Pid':456}},
                    {**original,'State':{**original['State'],'Running':False}}]:
            with self.assertRaises(RuntimeError): fixture.sentinel_contract(bad,original)

    def test_real_source_edit_preserves_project_inputs_and_refuses_unexpected_source(self):
        previous=Path.cwd()
        with tempfile.TemporaryDirectory() as directory:
            os.chdir(directory)
            try:
                root=Path.cwd()/APP;project=root/'project';project.mkdir(parents=True)
                for name in ('Dockerfile','wendy.json','unrelated.txt'): (project/name).write_text('keep '+name+'\n')
                path=project/'main.py';path.write_bytes(fixture.source(APP,'first'))
                state={'id':APP,'root':str(root),'inputs':fixture.inputs({'root':str(root)})}
                fixture.save(state);before=fixture.inputs(state)
                fixture.edit(APP)
                self.assertEqual(fixture.inputs(state),before)
                self.assertEqual(path.read_bytes(),fixture.source(APP,'second'))
                with self.assertRaises(RuntimeError): fixture.edit(APP)
                path.write_bytes(fixture.source(APP,'first'))
                unrelated=project/'unrelated.txt';original_mode=unrelated.stat().st_mode & 0o7777
                unrelated.chmod(original_mode | 0o4000)
                self.assertNotEqual(fixture.inputs(state),before)
                with self.assertRaises(RuntimeError): fixture.edit(APP)
                unrelated.chmod(original_mode)
                (project/'unrelated.txt').write_text('unexpected edit')
                with self.assertRaises(RuntimeError): fixture.edit(APP)
            finally: os.chdir(previous)

    def test_source_links_refused_before_editing_an_external_file(self):
        previous=Path.cwd()
        with tempfile.TemporaryDirectory() as directory:
            os.chdir(directory)
            try:
                root=Path.cwd()/APP;project=root/'project';project.mkdir(parents=True)
                for name in ('Dockerfile','wendy.json','unrelated.txt'): (project/name).write_text('keep')
                state={'id':APP,'root':str(root),'inputs':fixture.inputs({'root':str(root)})}
                fixture.save(state)
                backup=Path('external-source');backup.write_bytes(fixture.source(APP,'first'))
                for hardlink in (False,True):
                    path=project/'main.py'
                    if hardlink: os.link(backup,path)
                    else: path.symlink_to(backup.resolve())
                    with self.assertRaises(RuntimeError): fixture.edit(APP)
                    self.assertEqual(backup.read_bytes(),fixture.source(APP,'first'))
                    path.unlink()
            finally: os.chdir(previous)

    def test_project_directory_link_refused_before_source_reads_or_edits(self):
        previous=Path.cwd()
        with tempfile.TemporaryDirectory() as directory:
            os.chdir(directory)
            try:
                root=Path.cwd()/APP;project=root/'project';project.mkdir(parents=True)
                for name in ('Dockerfile','wendy.json','unrelated.txt'): (project/name).write_text('keep')
                (project/'main.py').write_bytes(fixture.source(APP,'first'))
                state={'id':APP,'root':str(root),'inputs':fixture.inputs({'root':str(root)})}
                fixture.save(state);saved=fixture.STATE.read_bytes()
                external=Path.cwd()/'outside-project'
                project.rename(external);project.symlink_to(external,target_is_directory=True)
                before={p.name:(p.read_bytes(),p.stat().st_mode) for p in external.iterdir()}
                for operation in (lambda: fixture.inputs(state),lambda: fixture.edit(APP),
                                  lambda: fixture.verify(APP,'first')):
                    with self.assertRaisesRegex(RuntimeError,'unsafe project directory'): operation()
                    self.assertEqual({p.name:(p.read_bytes(),p.stat().st_mode)
                                      for p in external.iterdir()},before)
                    self.assertEqual(fixture.STATE.read_bytes(),saved)
            finally: os.chdir(previous)

    def test_actual_cli_file_read_preserves_crlf_and_lone_cr_before_validation(self):
        stdout,stderr=fixture.expected_output(APP,'first')
        with tempfile.TemporaryDirectory() as directory:
            root=Path(directory)
            for ending in ('\n','\r\n','\r'):
                raw=tuple(stream.replace('\n',ending).encode() for stream in (stdout,stderr))
                for name,data in zip(('stdout','stderr'),raw): (root/('first.'+name)).write_bytes(data)
                actual=fixture.read_cli_streams(root,'first')
                self.assertEqual(tuple(s.encode() for s in actual),raw)
                if ending=='\n': fixture.output_contract(*actual,APP,'first',cli=True)
                else:
                    with self.assertRaises(RuntimeError): fixture.output_contract(*actual,APP,'first',cli=True)

    def test_actual_subprocess_log_capture_preserves_crlf_and_lone_cr_before_validation(self):
        stdout,stderr=fixture.expected_output(APP,'first')
        for ending in ('\n','\r\n','\r'):
            raw=tuple(stream.replace('\n',ending).encode() for stream in (stdout,stderr))
            child='import os; os.write(1,'+repr(raw[0])+'); os.write(2,'+repr(raw[1])+')'
            actual=fixture.capture_streams([sys.executable,'-c',child],dict(os.environ))
            self.assertEqual(tuple(s.encode() for s in actual),raw)
            if ending=='\n': fixture.output_contract(*actual,APP,'first')
            else:
                with self.assertRaises(RuntimeError): fixture.output_contract(*actual,APP,'first')

    def test_linked_state_and_wrong_identity_refused_before_cleanup_or_writes(self):
        previous=Path.cwd()
        with tempfile.TemporaryDirectory() as directory:
            os.chdir(directory)
            try:
                secret=Path('private-backup');secret.write_text('do not read as fixture instructions')
                for hardlink in (False,True):
                    if hardlink: os.link(secret,fixture.STATE)
                    else: fixture.STATE.symlink_to(secret)
                    for operation in (lambda: fixture.load(APP),lambda: fixture.cleanup(APP),
                                      lambda: fixture.save({'id':APP})):
                        with self.assertRaises(RuntimeError): operation()
                    self.assertEqual(secret.read_text(),'do not read as fixture instructions')
                    fixture.STATE.unlink()
                root=Path(APP);root.mkdir()
                fixture.save({'id':APP,'root':str(root.resolve()),'armed':False})
                with self.assertRaises(RuntimeError): fixture.cleanup('wrong')
                self.assertTrue(root.exists())
                fixture.cleanup(APP)
                self.assertFalse(root.exists());self.assertFalse(fixture.STATE.exists())
            finally: os.chdir(previous)


if __name__ == '__main__': unittest.main()
