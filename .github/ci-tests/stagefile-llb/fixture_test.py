"""Offline filesystem and observation-oracle controls; never simulate Wendy/Docker."""
import copy
import hashlib
import json
import pathlib
import os
import subprocess
import sys
import tempfile
import unittest

from fixture import image_contract, payload_contract, owned, project_setup, unchanged, MARKER


class FixtureControls(unittest.TestCase):
    def test_image_oracle_rejects_wrong_platform_command_and_source_bytes(self):
        good = {'Os':'linux','Architecture':'arm64','Config':{'User':'65532','Entrypoint':['python3','main.py'],'Cmd':None},
                'RootFS':{'Layers':['locked-base','source-layer']}}
        base = {'RootFS':{'Layers':['locked-base']}}
        image_contract(good,b'print(1)\n',b'print(1)\n',base)
        for field, value in [('Architecture','amd64'),('Os','darwin')]:
            with self.subTest(field=field):
                bad=copy.deepcopy(good); bad[field]=value
                with self.assertRaises(RuntimeError): image_contract(bad,b'print(1)\n',b'print(1)\n',base)
        for field,value in [('User','0'),('User','root'),('Entrypoint',['python3']),('Cmd',['false'])]:
            with self.subTest(field=field):
                bad=copy.deepcopy(good); bad['Config'][field]=value
                with self.assertRaises(RuntimeError): image_contract(bad,b'print(1)\n',b'print(1)\n',base)
        for wrong in (b'print(0)\n',b'print(1)',b'print(1)\r\n'):
            with self.assertRaises(RuntimeError): image_contract(good,wrong,b'print(1)\n',base)

        bad=copy.deepcopy(good); bad['RootFS']['Layers'][0]='WRONG base'
        with self.assertRaises(RuntimeError): image_contract(bad,b'print(1)\n',b'print(1)\n',base)

    def test_http_oracle_rejects_stale_payload_and_wrong_application(self):
        good={'service':'api','wendy_app_id':'owned','hostname':'owned','ip':'127.0.0.1',
              'wendy_hostname':'owned','note':'edited'}
        payload_contract(good,'owned','edited')
        for field in good:
            bad={**good,field:'WRONG'}
            with self.subTest(field=field), self.assertRaises(RuntimeError):
                payload_contract(bad,'owned','edited')

    def test_cleanup_ownership_refuses_same_name_with_foreign_label(self):
        state={'id':'owned'}
        good={'Name':'/owned-first','Config':{'Labels':{'sh.wendy.e2e.llb-owner':'owned'}}}
        owned(good,state,'owned-first')
        for bad in ({**good,'Name':'/other'}, {'Name':'/owned-first','Config':{'Labels':{}}}):
            with self.assertRaises(RuntimeError): owned(bad,state,'owned-first')

    def test_real_example_copy_lock_and_edit_boundary(self):
        repo=pathlib.Path(__file__).resolve().parents[3]
        example=repo/'Examples/IsolatedServices/api'
        before={p.name:hashlib.sha256(p.read_bytes()).hexdigest() for p in example.iterdir() if p.is_file()}
        with tempfile.TemporaryDirectory() as directory:
            root=pathlib.Path(directory)
            inputs=project_setup(root/'project',example,'e2e-llb-offline')
            state={'root':str(root),'inputs':inputs}
            unchanged(state)
            source=root/'project/main.py'
            source.write_bytes(source.read_bytes().replace(MARKER.encode(),b'changed application payload'))
            unchanged(state)
            for name in ('build.stagefile.yaml','build.stagefile.lock.yaml'):
                self.assertEqual((root/'project'/name).read_bytes(),(example/name).read_bytes())
            lock=root/'project/build.stagefile.lock.yaml'
            lock.write_bytes(lock.read_bytes()+b'\n# unexpected mutation\n')
            with self.assertRaises(RuntimeError): unchanged(state)
        self.assertEqual(before,{p.name:hashlib.sha256(p.read_bytes()).hexdigest() for p in example.iterdir() if p.is_file()})


    def test_real_public_source_mode_survives_private_umask_edit_and_rejects_mode_only_regression(self):
        example=pathlib.Path(__file__).resolve().parents[3]/'Examples/IsolatedServices/api'
        before={p.name:(p.read_bytes(),p.stat().st_mode) for p in example.iterdir() if p.is_file()}
        for mask in (0o077,0o022,0o002):
            with self.subTest(umask=oct(mask)),tempfile.TemporaryDirectory() as directory:
                root=pathlib.Path(directory);root.chmod(0o700)
                previous=os.umask(mask)
                try:inputs=project_setup(root/'project',example,'e2e-llb-modes')
                finally:os.umask(previous)
                path=root/'project/main.py';state={'root':str(root),'inputs':inputs}
                self.assertEqual(root.stat().st_mode & 0o7777,0o700)
                self.assertEqual(path.stat().st_mode & 0o7777,0o644)
                self.assertEqual(path.read_bytes(),(example/'main.py').read_bytes())
                unchanged(state)
                path.write_bytes(path.read_bytes().replace(MARKER.encode(),b'changed application payload'))
                self.assertEqual(path.stat().st_mode & 0o7777,0o644)
                unchanged(state)
                content=path.read_bytes();path.chmod(0o600)
                with self.assertRaisesRegex(RuntimeError,'mode 0644'):unchanged(state)
                self.assertEqual(path.read_bytes(),content)
        self.assertEqual(before,{p.name:(p.read_bytes(),p.stat().st_mode) for p in example.iterdir() if p.is_file()})

    def test_preexisting_linked_state_is_refused_without_touching_its_target(self):
        driver=pathlib.Path(__file__).with_name('fixture.py').resolve()
        example=driver.parents[3]/'Examples/IsolatedServices/api'
        with tempfile.TemporaryDirectory() as directory:
            home=pathlib.Path(directory); work=home/'work'; work.mkdir()
            target=home/'unrelated.json'; original=b'{"keep":"unrelated bytes"}\n'; target.write_bytes(original)
            state=work/'llb-state.json'; state.symlink_to(target)
            env={**os.environ,'HOME':str(home)}
            for command in (['prepare','e2e-llb-a1',str(example)],['cleanup','e2e-llb-a1']):
                result=subprocess.run([sys.executable,'-I',str(driver),*command],cwd=work,env=env,
                                      capture_output=True,timeout=5)
                self.assertNotEqual(result.returncode,0)
                self.assertEqual(target.read_bytes(),original)
                self.assertTrue(state.is_symlink())
            self.assertEqual(set(work.iterdir()),{state})


if __name__ == '__main__': unittest.main()
