namespace {
struct ReferenceMatch {cv::Point3f point;cv::Point2f pixel;};
using ReferenceMatches=std::vector<ReferenceMatch>;
ReferenceMatches uniqueReferences(const ReferenceMatches&input,bool rejectConflicts){
 std::vector<bool> blocked(input.size(),false);ReferenceMatches out;
 if(rejectConflicts)for(size_t i=0;i<input.size();++i)for(size_t j=i+1;j<input.size();++j)
  if(cv::norm(input[i].pixel-input[j].pixel)<3&&cv::norm(input[i].point-input[j].point)>.10)blocked[i]=blocked[j]=true;
 for(size_t i=0;i<input.size();++i)if(!blocked[i]){
  out.push_back(input[i]);for(size_t j=i+1;j<input.size();++j)if(cv::norm(input[i].pixel-input[j].pixel)<3||cv::norm(input[i].point-input[j].point)<.05)blocked[j]=true;
 }
 std::stable_sort(out.begin(),out.end(),[](auto&a,auto&b){return a.pixel.y!=b.pixel.y?a.pixel.y<b.pixel.y:a.pixel.x<b.pixel.x;});
 return out;
}
ReferenceMatches referenceMatches(const std::vector<cv::Point3f>&points,const cv::Mat&descriptors,
 const std::vector<cv::KeyPoint>&keys,const cv::Mat&query,double scale,bool binary){
 if(descriptors.rows<2||query.empty())return {};
 std::vector<std::vector<cv::DMatch>> matches;cv::BFMatcher(binary?cv::NORM_HAMMING:cv::NORM_L2).knnMatch(query,descriptors,matches,std::min(32,descriptors.rows));
 std::vector<cv::DMatch> accepted;
 for(auto&neighbors:matches){if(neighbors.size()<2)continue;size_t rival=1;
  while(rival<neighbors.size()&&cv::norm(points[neighbors[0].trainIdx]-points[neighbors[rival].trainIdx])<=.10)++rival;
  if(rival<neighbors.size()&&neighbors[0].distance<.80*neighbors[rival].distance)accepted.push_back(neighbors[0]);
 }
 std::stable_sort(accepted.begin(),accepted.end(),[](auto&a,auto&b){return a.distance<b.distance;});
 ReferenceMatches pairs;for(auto&m:accepted)pairs.push_back({points[m.trainIdx],keys[m.queryIdx].pt/float(scale)});
 return uniqueReferences(pairs,false);
}
float coordinateMedian(std::vector<float> values){std::sort(values.begin(),values.end());size_t mid=values.size()/2;return values.size()%2?values[mid]:(values[mid-1]+values[mid])*.5f;}
std::vector<ReferenceMatches> referenceHypotheses(const cv::Mat&raw,Map&m,const double*known){
 cv::Mat rectified,K,D;
 if(known){K=(cv::Mat_<double>(3,3)<<known[0],0,known[2],0,known[1],known[3],0,0,1);D=cv::Mat(5,1,CV_64F,const_cast<double*>(known+4));if(!validLens(K,D,raw.cols,raw.rows))return {};cv::undistort(raw,rectified,K,D,K);}else{rectified=raw;}
 double scale=std::min(1.,960./std::max(raw.cols,raw.rows));cv::Mat image;cv::resize(rectified,image,cv::Size(),scale,scale,cv::INTER_AREA);
 std::vector<cv::KeyPoint> siftKeys,orbKeys;cv::Mat sift,orb;
 cv::SIFT::create(3000)->detectAndCompute(image,cv::noArray(),siftKeys,sift);if(!sift.empty())sift=rootDescriptors(sift);
 cv::ORB::create(2000,1.2f,8,12,0,2,cv::ORB::HARRIS_SCORE,31,10)->detectAndCompute(image,cv::noArray(),orbKeys,orb);
 std::vector<ReferenceMatches> hypotheses;
 for(const auto&view:m.views){
  auto pairs=referenceMatches(view.siftPoints,view.sift.empty()?view.sift:rootDescriptors(view.sift),siftKeys,sift,scale,false);
  auto corners=referenceMatches(view.orbPoints,view.orb,orbKeys,orb,scale,true);pairs.insert(pairs.end(),corners.begin(),corners.end());pairs=uniqueReferences(pairs,true);
  if(pairs.size()>=12){
   std::vector<cv::Point2f> source,query;const auto&T=view.transform;
   for(auto&match:pairs){cv::Vec3d p(match.point.x-T[12],match.point.y-T[13],match.point.z-T[14]);double x=T[0]*p[0]+T[1]*p[1]+T[2]*p[2],y=T[4]*p[0]+T[5]*p[1]+T[6]*p[2],z=T[8]*p[0]+T[9]*p[1]+T[10]*p[2];if(z<=.1){source.clear();break;}source.emplace_back(x/z*view.k[0]+view.k[2],y/z*view.k[1]+view.k[3]);query.push_back(match.pixel);}
   cv::Mat mask;if(source.size()==pairs.size())try{cv::setRNGSeed(7);cv::findFundamentalMat(source,query,cv::USAC_MAGSAC,1.5,.999,1000,mask);}catch(const cv::Exception&){}
   ReferenceMatches supported;if(mask.total()==pairs.size())for(size_t i=0;i<pairs.size();++i)if(mask.at<uint8_t>(int(i)))supported.push_back(pairs[i]);pairs=std::move(supported);
  }
  if(known&&!pairs.empty()){
   std::vector<cv::Point3f> rays;std::vector<cv::Point2f> pixels;
   for(auto&v:pairs)rays.emplace_back((v.pixel.x-known[2])/known[0],(v.pixel.y-known[3])/known[1],1);
   cv::projectPoints(rays,cv::Vec3d(),cv::Vec3d(),K,D,pixels);ReferenceMatches kept;
   for(size_t i=0;i<pairs.size();++i)if(pixels[i].x>=0&&pixels[i].y>=0&&pixels[i].x<raw.cols&&pixels[i].y<raw.rows){pairs[i].pixel=pixels[i];kept.push_back(pairs[i]);}pairs=uniqueReferences(kept,true);
  }
  hypotheses.push_back(std::move(pairs));
 }
 std::stable_sort(hypotheses.begin(),hypotheses.end(),[](auto&a,auto&b){return a.size()>b.size();});if(hypotheses.size()>6)hypotheses.resize(6);
 ReferenceMatches all;std::vector<int> sources;
 for(size_t v=0;v<hypotheses.size();++v)for(auto&p:hypotheses[v]){all.push_back(p);sources.push_back(int(v));}
 struct Vote {int support;ReferenceMatch match;};std::vector<Vote> votes;
 for(size_t i=0;i<all.size();++i){std::set<int> views;std::array<std::vector<float>,5> coordinates;
  for(size_t j=0;j<all.size();++j)if(cv::norm(all[i].point-all[j].point)<.10&&cv::norm(all[i].pixel-all[j].pixel)<3){views.insert(sources[j]);auto&p=all[j];coordinates[0].push_back(p.point.x);coordinates[1].push_back(p.point.y);coordinates[2].push_back(p.point.z);coordinates[3].push_back(p.pixel.x);coordinates[4].push_back(p.pixel.y);}
  if(views.size()>=2)votes.push_back({int(views.size()),{cv::Point3f(coordinateMedian(coordinates[0]),coordinateMedian(coordinates[1]),coordinateMedian(coordinates[2])),cv::Point2f(coordinateMedian(coordinates[3]),coordinateMedian(coordinates[4]))}});
 }
 std::stable_sort(votes.begin(),votes.end(),[](auto&a,auto&b){return a.support>b.support;});
 for(int minimum:{2,3}){ReferenceMatches pairs;for(auto&v:votes)if(v.support>=minimum)pairs.push_back(v.match);hypotheses.push_back(uniqueReferences(pairs,true));}
 return hypotheses;
}
// A small RANSAC subset must not hide widespread disagreement in the full
// reference hypothesis. Pose fitting already checks disjoint folds internally.
bool supportedReferencePose(const WSLocalization&fit,const ReferenceMatches&pairs,int width,int height){
 if(pairs.size()<12)return false;
 cv::Mat R(3,3,CV_64F),center(3,1,CV_64F);
 for(int r=0;r<3;++r){center.at<double>(r)=fit.world_from_camera[12+r];for(int c=0;c<3;++c)R.at<double>(r,c)=fit.world_from_camera[r*4+c];}
 cv::Mat t=-R*center,rotation;cv::Rodrigues(R,rotation);
 cv::Mat K=(cv::Mat_<double>(3,3)<<fit.fx,0,fit.cx,0,fit.fy,fit.cy,0,0,1),D(5,1,CV_64F,const_cast<double*>(fit.distortion));
 std::vector<cv::Point3f> points;for(auto&p:pairs)points.push_back(p.point);
 std::vector<cv::Point2f> projected;cv::projectPoints(points,rotation,t,K,D,projected);
 int supported=0,checked=0,checkedSupported=0;double pixelScale=double(std::max(width,height))/640;
 for(size_t i=0;i<pairs.size();++i){auto&p=pairs[i].point;double z=R.at<double>(2,0)*p.x+R.at<double>(2,1)*p.y+R.at<double>(2,2)*p.z+t.at<double>(2);bool valid=z>.1&&cv::norm(projected[i]-pairs[i].pixel)<3*pixelScale;
  supported+=valid;if(i%3==0){++checked;checkedSupported+=valid;}
 }
 return supported>=.65*pairs.size()&&checkedSupported>=4&&checkedSupported>=.8*checked;
}
bool incompatibleReferencePoses(const WSLocalization&a,const WSLocalization&b){
 double distance=0,trace=0;for(int r=0;r<3;++r){distance+=std::pow(a.world_from_camera[12+r]-b.world_from_camera[12+r],2);for(int c=0;c<3;++c)trace+=a.world_from_camera[c*4+r]*b.world_from_camera[c*4+r];}
 return std::sqrt(distance)>.2||std::acos(std::clamp((trace-1)*.5,-1.,1.))>5*CV_PI/180||std::abs(std::log(a.fx/b.fx))>.08;
}
}
static WSLocalization localize(void*p,const uint8_t*gray,int32_t w,int32_t h,const double*known,bool estimated){
 WSLocalization best=legacyLocalize(p,gray,w,h,known,estimated);
 if(!p||!gray||!imageSize(w,h)||(known&&!finiteValues(known,9)))return best;
 auto&m=*static_cast<Map*>(p);if(m.views.empty())return best;
 try{
  std::vector<WSLocalization> verified;if(best.success)verified.push_back(best);
  for(auto&pairs:referenceHypotheses(cv::Mat(h,w,CV_8U,const_cast<uint8_t*>(gray)),m,known)){
   std::vector<double> xyz,uv;for(auto&v:pairs){xyz.insert(xyz.end(),{v.point.x,v.point.y,v.point.z});uv.insert(uv.end(),{v.pixel.x,v.pixel.y});}
   cv::setRNGSeed(7);auto result=solveCamera(xyz.data(),uv.data(),int(pairs.size()),w,h,known,estimated);
   if(result.success&&!supportedReferencePose(result,pairs,w,h)){result.success=0;result.reason=5;}
   if(result.success)verified.push_back(result);else if(!best.success&&result.matches>=best.matches)best=result;
  }
  if(verified.empty())return best;
  std::stable_sort(verified.begin(),verified.end(),[](auto&a,auto&b){return a.inliers!=b.inliers?a.inliers>b.inliers:a.rms<b.rms;});best=verified.front();
  for(size_t i=1;i<verified.size();++i)if(verified[i].inliers>=best.inliers*.8&&incompatibleReferencePoses(best,verified[i])){best.success=0;best.reason=8;return best;}
  return best;
 }catch(...){best.success=0;best.reason=6;return best;}
}
