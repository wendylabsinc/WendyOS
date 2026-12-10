from types import SimpleNamespace
import unittest
import numpy as np
import torch
from house.reference_retrieval import representatives, RetrievalIndex, PROTOTYPES, SHORTLIST

class RetrievalTests(unittest.TestCase):
    def test_prototypes_use_metric_landmarks_and_have_bounded_size(self):
        descriptors=np.eye(64,128,dtype=np.float32)
        xyz=np.full((64,3),np.nan);xyz[32:]=1
        view=dict(descriptors=descriptors,xyz=xyz,scores=np.arange(64,dtype=np.float32))
        result=representatives(view)
        self.assertEqual(result.shape,(PROTOTYPES,128))
        self.assertTrue((result[:,:32]==0).all())

    def test_dense_bank_shortlist_retains_exact_view_and_legacy_arrays(self):
        rng=np.random.default_rng(42);views=[]
        for i in range(100):
            descriptors=rng.normal(size=(64,128)).astype(np.float32)
            descriptors/=np.linalg.norm(descriptors,axis=1,keepdims=True)
            view=dict(descriptors=descriptors,xyz=np.ones((64,3)),scores=rng.random(64))
            if i%2:view['retrieval']=representatives(view)
            views.append(view)
        index=RetrievalIndex(views,SimpleNamespace(torch=torch,device='cpu'))
        result=index.rank(views[37])
        self.assertEqual(len(result),SHORTLIST)
        self.assertEqual(result[0],37)

if __name__=='__main__':unittest.main()
