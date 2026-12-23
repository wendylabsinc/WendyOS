"""A compact shortlist keeps dense reference banks within the live-frame budget."""
import numpy as np

PROTOTYPES = 32
SHORTLIST = 64


def representatives(view):
    descriptors = view['descriptors']
    valid = np.flatnonzero(np.isfinite(view['xyz']).all(axis=1))
    if not len(valid):
        valid = np.arange(len(descriptors))
    features = descriptors[valid]
    # Descriptor diversity preserves uncommon landmarks that an average loses.
    selected = [int(np.argmax(view.get('scores', np.ones(len(descriptors)))[valid]))]
    similarity = features@features[selected[0]]
    for _ in range(min(PROTOTYPES, len(features))-1):
        selected.append(int(np.argmin(similarity)))
        similarity = np.maximum(similarity, features@features[selected[-1]])
    if len(selected) < PROTOTYPES:
        selected.extend([selected[-1]]*(PROTOTYPES-len(selected)))
    return np.ascontiguousarray(features[selected], dtype=np.float32)


class RetrievalIndex:
    def __init__(self, views, engine):
        self.views = views
        self.torch, self.device = engine.torch, engine.device
        self.prototypes = self.torch.from_numpy(np.stack([v['retrieval'] if 'retrieval' in v else representatives(v) for v in views])).to(self.device)

    def rank(self, query):
        torch = self.torch
        with torch.inference_mode():
            q = torch.from_numpy(np.ascontiguousarray(query['descriptors'][::max(1, len(query['descriptors'])//96)])).to(self.device)
            indices = np.arange(len(self.views))
            if len(indices) > SHORTLIST:
                scores = []
                for block in self.prototypes.split(128):
                    scores.append(torch.einsum('qd,bkd->bqk', q, block).max(dim=2).values.mean(dim=1))
                indices = torch.cat(scores).topk(SHORTLIST).indices.cpu().numpy()
            scores = []
            for index in indices:
                descriptors = torch.from_numpy(self.views[index]['descriptors']).to(self.device)
                scores.append((q@descriptors.T).max(dim=1).values.mean())
            ordered = torch.stack(scores).argsort(descending=True).cpu().numpy()
            return indices[ordered].tolist()
